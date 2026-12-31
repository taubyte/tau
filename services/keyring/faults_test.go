package keyring

import (
	"context"
	"crypto/rand"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/cloudflare/circl/secretsharing"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// mute is a node that says it serves the keyring and answers nothing: up, found by
// discovery, and broken.
func (c *cluster) mute() peer.ID {
	c.t.Helper()
	p := c.mn.Mock(c.t.Context())
	c.t.Cleanup(p.Close)
	p.Host().SetStreamHandler(Protocol, func(s network.Stream) { s.Reset() })
	require.NoError(c.t, c.mn.LinkAll())
	for _, other := range c.nodes {
		require.NoError(c.t, p.Host().Connect(c.t.Context(), other.Host().Peerstore().PeerInfo(other.ID())))
	}
	return p.ID()
}

func TestARoundAPeerCannotFinishIsGivenUpAndRetired(t *testing.T) {
	c := newCluster(t, 1, withRoundTimeout(300*time.Millisecond))
	first := c.awaitRing()
	leader := c.leader()

	broken := c.mute()
	var given string
	require.Eventually(t, func() bool {
		paths, err := leader.storage.Keys(retiredPrefix)
		if err != nil {
			return false
		}
		for _, p := range paths {
			if id := p[len(retiredPrefix):]; id != first.GetId() {
				given = id
				return true
			}
		}
		return false
	}, 30*time.Second, 20*time.Millisecond, "a round a broken peer stalled was never given up")

	// It is retired, not recorded: no client is ever offered it, and the ring in use
	// stays the one before.
	_, err := ring(leader.storage, given)
	require.ErrorIs(t, err, ErrNotFound)
	all, err := rings(leader.storage)
	require.NoError(t, err)
	require.NotEmpty(t, all)
	assert.Equal(t, first.GetId(), all[0].GetId())
	assert.NotContains(t, all[0].GetPeers(), broken.String())
	_, err = leader.local.Get(t.Context(), given)
	assert.Error(t, err, "the leader kept its share of a round it gave up")
}

// taking is a peer's dealer that takes every contribution sent to it.
type taking struct {
	keyringv1connect.UnimplementedDealerServiceHandler
	mu   sync.Mutex
	took []*keyringv1.Contribution
}

func (d *taking) Contribute(_ context.Context, req *connect.Request[keyringv1.Contribution]) (*connect.Response[keyringv1.Empty], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.took = append(d.took, req.Msg)
	return connect.NewResponse(&keyringv1.Empty{}), nil
}

func (d *taking) from() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, c := range d.took {
		out = append(out, c.GetRound()+" "+c.GetFrom())
	}
	return out
}

// A peer joins a round only once a first contribution reaches it, so one the
// network lost is sent again rather than leaving the round to time out.
func TestAContributionTheNetworkLostIsSentAgain(t *testing.T) {
	mn := peertest.Net(t)
	srv := idleOn(t, mn, broken{})
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, p.Host().Connect(t.Context(), srv.host.Peerstore().PeerInfo(srv.host.ID())))

	dealer := &taking{}
	mux := http.NewServeMux()
	mux.Handle(keyringv1connect.NewDealerServiceHandler(dealer, codec.Option()))
	var listening sync.Once
	p.Host().SetStreamHandler(Protocol, func(s network.Stream) {
		s.Reset()
		listening.Do(func() {
			p.Host().RemoveStreamHandler(Protocol)
			server, err := rpc.Listen(t.Context(), p.Host(), Protocol, mux)
			if err != nil {
				t.Error(err)
				return
			}
			t.Cleanup(func() { server.Close() })
		})
	})

	peers := slices.Sorted(slices.Values([]string{srv.self(), p.ID().String()}))
	r, err := srv.joinRound(t.Context(), roundID(1, peers), 1, peers)
	require.NoError(t, err)
	require.NoError(t, srv.contribute(r, p.ID().String()), "a contribution whose stream was reset was given up")
	assert.Contains(t, dealer.from(), r.id+" "+srv.self())
}

func TestARepairThatCannotReachAPeerIsReported(t *testing.T) {
	c := newCluster(t, 3, WithMinInterval(0))
	ring := c.awaitRing()
	// A key keeps the ring from being retired once the roster moves on.
	storeKey(t, c.leader(), ref("cm", "domain"), ring, newKey(t))

	gone := c.follower()
	var other *server
	for _, s := range c.live() {
		if s != gone {
			other = s
		}
	}
	require.NoError(t, gone.Close())
	require.NoError(t, other.local.Delete(t.Context(), ring.GetId()))

	err := other.repair(t.Context())
	require.ErrorContains(t, err, "replay from")
	_, err = other.local.Get(t.Context(), ring.GetId())
	assert.Error(t, err, "a share rebuilt without every peer's contribution")
}

// leaderless is storage that does not lead and knows no leader to send a write to.
type leaderless struct{ Storage }

func (leaderless) Leading() bool            { return false }
func (leaderless) Leader() (peer.ID, error) { return "", errNoLeader }
func (l leaderless) Healthy() bool          { return false }

func TestAWriteWithNoLeaderIsRefusedToBeRetried(t *testing.T) {
	h := &keyringHandler{idle(t, leaderless{broken{}})}

	_, err := h.Store(t.Context(), connect.NewRequest(&keyringv1.StoreRequest{Ref: ref("k"), Ring: "r", R: []byte("r"), Encrypted: []byte("e")}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	_, err = h.Release(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: ref("k"), Version: 1, Copy: garbledCopy}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	health, err := h.Health(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
	require.NoError(t, err)
	assert.False(t, health.Msg.GetHealthy(), "a keyring with no leader says so")
}

func TestNoRingIntervalLeavesNewRingsToTheRoster(t *testing.T) {
	clock := newFakeClock()
	c := newCluster(t, 1, WithRingEvery(0), withClock(clock))
	first := c.awaitRing()
	clock.advance(365 * 24 * time.Hour)
	for range 3 {
		require.NoError(t, c.leader().reconcile(t.Context()))
	}
	all, err := rings(c.leader().storage)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, first.GetId(), all[0].GetId())
}

func TestARingRecordThatDoesNotDecodeIsRefused(t *testing.T) {
	_, err := publicOf(&keyringv1.StoredRing{Id: "x", Public: []byte{1, 2, 3}})
	assert.Error(t, err)
	_, err = verificationOf(&keyringv1.StoredRing{Id: "x", Verification: [][]byte{{1, 2, 3}}})
	assert.Error(t, err)

	c := newCluster(t, 1)
	c.awaitRing()
	leader := c.leader()
	require.NoError(t, leader.storage.Write(Write{Key: ringPrefix + "garbled", Value: []byte{0xff, 0xff}}))
	_, err = rings(leader.storage)
	assert.Error(t, err)
	_, err = (&keyringHandler{leader}).Rings(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestARebuiltShareIsCheckedAgainstTheRingBeforeItIsKept(t *testing.T) {
	c := newCluster(t, 2, WithMinInterval(0))
	ring := c.awaitRing()
	leader, follower := c.leader(), c.follower()
	ctx := t.Context()

	// A record whose public half is not the one the peers' contributions sum to.
	// The follower's slot holds a placeholder its own repair leaves alone, so a share
	// kept from the forged record would replace it.
	forged := proto.Clone(ring).(*keyringv1.StoredRing)
	forged.Public[len(forged.Public)-1] ^= 1
	held, err := follower.local.Get(ctx, ring.GetId())
	require.NoError(t, err)
	placeholder := secretsharing.Share{ID: held.ID, Value: tdh.Group.RandomNonZeroScalar(rand.Reader)}
	require.NoError(t, follower.local.Put(ctx, ring.GetId(), placeholder))
	require.Error(t, rpctest.Sent(t, func() error { return follower.recoverShare(ctx, forged) }))
	kept, err := follower.local.Get(ctx, ring.GetId())
	require.NoError(t, err)
	require.True(t, kept.Value.IsEqual(placeholder.Value), "a share that does not belong to the ring was kept")
	require.NoError(t, follower.local.Put(ctx, ring.GetId(), held))

	// A record with no verification vector cannot check a rebuilt share at all.
	bare := proto.Clone(ring).(*keyringv1.StoredRing)
	bare.Verification = nil
	require.ErrorContains(t, rpctest.Sent(t, func() error { return follower.recoverShare(ctx, bare) }), "no verification vector")

	// One this node is not a peer of is not its to rebuild.
	stranger := proto.Clone(ring).(*keyringv1.StoredRing)
	stranger.Peers = []string{leader.self()}
	require.ErrorContains(t, follower.recoverShare(ctx, stranger), "not a peer")
}

func TestANodeComingToLeadMakesTheFirstRingWithoutWaitingItsInterval(t *testing.T) {
	start := time.Now()
	c := newCluster(t, 1, WithReconcileEvery(time.Hour))
	c.awaitRing()
	assert.Less(t, time.Since(start), 30*time.Second, "the first ring waited for the reconcile interval")
}
