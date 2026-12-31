package keyring

import (
	"bytes"
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/cloudflare/circl/secretsharing"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// behind is a follower's storage that has applied nothing yet.
type behind struct {
	broken
	leader peer.ID
	err    error
}

func (behind) Get(string) ([]byte, bool, error) { return nil, false, nil }
func (behind) Keys(string) ([]string, error)    { return nil, nil }
func (behind) Leading() bool                    { return false }
func (b behind) Leader() (peer.ID, error)       { return b.leader, b.err }
func (behind) Healthy() bool                    { return true }

// lagging is a keyring node on the cluster's network whose storage has applied
// nothing, its leader as storage names it.
func (c *cluster) lagging(storage behind) *server {
	c.t.Helper()
	p := c.mn.Mock(c.t.Context())
	c.t.Cleanup(p.Close)
	require.NoError(c.t, c.mn.LinkAll())
	for _, other := range c.nodes {
		require.NoError(c.t, p.Host().Connect(c.t.Context(), other.Host().Peerstore().PeerInfo(other.ID())))
	}
	m := &machine{Node: p, root: c.t.TempDir(), Served: &service.Served{}}
	atRest, err := newAtRest(p.Host(), "")
	require.NoError(c.t, err)
	local, err := openShares(m.root, atRest, systemClock{})
	require.NoError(c.t, err)
	o, err := resolve(nil)
	require.NoError(c.t, err)
	srv := &server{}
	srv.assemble(m, storage, local, o)
	c.t.Cleanup(func() { srv.Close() })
	return srv
}

func TestAPeerThatLagsReadsAKeyJustStoredFromTheLeader(t *testing.T) {
	c := newCluster(t, 2)
	ring := c.awaitRing()
	leader := c.leader()
	ctx := t.Context()
	k := ref("fresh")
	stored := storeKey(t, leader, k, ring, bytes.Repeat([]byte{1}, 32))
	lag := c.lagging(behind{leader: leader.host.ID()})

	got, err := rpctest.Again(t, func() (*connect.Response[keyringv1.StoredKey], error) {
		return (&keyringHandler{lag}).Key(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: k, Version: 1}))
	})
	require.NoError(t, err, "a peer that had not applied a key yet said it was not there")
	assert.Equal(t, stored.GetNewest().GetR(), got.Msg.GetR())

	// A copy named is the copy read from the leader, and no other is.
	named := &keyringv1.KeyRequest{Ref: k, Version: 1, Copy: stored.GetNewest().GetCopy()}
	got, err = (&keyringHandler{lag}).Key(ctx, connect.NewRequest(named))
	require.NoError(t, err)
	assert.True(t, proto.Equal(stored.GetNewest(), got.Msg))
	_, err = (&keyringHandler{lag}).Key(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: k, Version: 1, Copy: strings.Repeat("0", 2*copyBytes)}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// A read another node already sent goes no further.
	sent := connect.NewRequest(&keyringv1.KeyRequest{Ref: k, Version: 1})
	sent.Header().Set(sentHeader, "1")
	_, err = (&keyringHandler{lag}).Key(ctx, sent)
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// What the leader does not hold either is not there, and the leader reads
	// behind a barrier before saying so.
	_, err = rpctest.Again(t, func() (*connect.Response[keyringv1.StoredKey], error) {
		return (&keyringHandler{lag}).Key(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: ref("absent")}))
	})
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = rpctest.Again(t, func() (*keyringv1.StoredKey, error) {
		return leader.read(ctx, &keyringv1.KeyRequest{Ref: ref("absent")}, false)
	})
	require.ErrorIs(t, err, ErrNotFound)

	// A partial on a peer that lags is made against the key the leader holds.
	id, err := tdh.ParticipantID("lagging")
	require.NoError(t, err)
	require.NoError(t, lag.local.Put(ctx, ring.GetId(), secretsharing.Share{ID: id, Value: tdh.Group.RandomNonZeroScalar(rand.Reader)}))
	_, err = rpctest.Again(t, func() (*tdh.Partial, error) { return lag.partial(ctx, &keyringv1.KeyRequest{Ref: k, Version: 1}) })
	require.NoError(t, err)
	_, err = rpctest.Again(t, func() (*tdh.Partial, error) { return lag.partial(ctx, named) })
	require.NoError(t, err)

	// Without a leader, a peer answers with what it holds.
	alone := c.lagging(behind{err: errors.New("no leader")})
	_, err = alone.read(ctx, &keyringv1.KeyRequest{Ref: k, Version: 1}, false)
	require.ErrorIs(t, err, ErrNotFound)
}
