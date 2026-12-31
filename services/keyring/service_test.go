package keyring

import (
	"bytes"
	"crypto/rand"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

func newKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	_, err := rand.Read(k)
	require.NoError(t, err)
	return k
}

func TestAStoredKeyOpensOnlyFromAThresholdOfPartials(t *testing.T) {
	c := newCluster(t, 3)
	ring := c.awaitRing()
	require.EqualValues(t, 2, ring.GetThreshold())

	key := newKey(t)
	// Stored says what one store did only when the network carried it intact: a send
	// it faulted may have stored the key, and the send after answers with that.
	var (
		r      *keyringv1.KeyRef
		stored *keyringv1.Stored
	)
	for run := 0; ; run++ {
		r = ref("cm", "domain", strconv.Itoa(run))
		before := c.faults()
		stored = storeKey(t, c.follower(), r, ring, key)
		require.EqualValues(t, 1, stored.GetNewest().GetVersion())
		require.Equal(t, ring.GetId(), stored.GetNewest().GetRing())
		if c.faults() == before {
			break
		}
	}
	require.True(t, stored.GetStored())

	var got []byte
	require.Eventually(t, func() bool {
		var err error
		got, err = openKey(t.Context(), c, stored.GetNewest(), ring)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, key, got)

	// The storage holds the key encrypted, never in the clear, once the leader of the
	// moment has applied it.
	var raw []byte
	require.Eventually(t, func() bool {
		var held bool
		var err error
		raw, held, err = c.leader().storage.Get(copyPath(r, 1, stored.GetNewest().GetCopy()))
		return err == nil && held
	}, 10*time.Second, 20*time.Millisecond)
	assert.NotContains(t, string(raw), string(key))

	// One peer's partial is not enough.
	c.stop(2)
	c.stop(1)
	_, err := openKey(t.Context(), c, stored.GetNewest(), ring)
	require.Error(t, err, "a key opened below its ring's threshold")
}

func TestAStoreInsideTheMinimumIntervalAnswersWithTheNewest(t *testing.T) {
	clock := newFakeClock()
	c := newCluster(t, 2, WithMinInterval(time.Minute), withClock(clock))
	ring := c.awaitRing()

	// Stored says what one store did only when the network carried it intact.
	for run := 0; ; run++ {
		r := ref("auth", "signing", strconv.Itoa(run))
		before := c.faults()
		first := storeKey(t, c.leader(), r, ring, newKey(t))
		require.EqualValues(t, 1, first.GetNewest().GetVersion())

		// Two nodes minting at once end with one key: the later gets the first back.
		var second *keyringv1.Stored
		require.NoError(t, c.throughFollower(func(s *server) error {
			var err error
			second, err = storeOnce(t, s, r, ring, newKey(t))
			return err
		}))
		assert.False(t, second.GetStored())
		assert.EqualValues(t, 1, second.GetNewest().GetVersion())
		assert.Equal(t, first.GetNewest().GetEncrypted(), second.GetNewest().GetEncrypted())

		clock.advance(time.Minute)
		third := storeKey(t, c.follower(), r, ring, newKey(t))
		assert.EqualValues(t, 2, third.GetNewest().GetVersion())
		if c.faults() == before {
			assert.True(t, first.GetStored())
			assert.True(t, third.GetStored())
			return
		}
	}
}

func TestOnlyTheNewestVersionsAreKept(t *testing.T) {
	clock := newFakeClock()
	c := newCluster(t, 1, WithMaxVersions(3), WithMinInterval(time.Second), withClock(clock))
	ring := c.awaitRing()
	s := c.leader()
	r := ref("vault", "shop", "prod")

	for range 5 {
		require.True(t, storeKey(t, s, r, ring, newKey(t)).GetStored())
		clock.advance(time.Second)
	}
	// The versions past the newest three are released, and go a lease on.
	clock.advance(defaultLease)
	require.Eventually(t, func() bool {
		all, err := versions(s.storage, r)
		if err != nil {
			return false
		}
		var kept []uint64
		for _, k := range all {
			kept = append(kept, k.GetVersion())
		}
		return slices.Equal([]uint64{3, 4, 5}, kept)
	}, 30*time.Second, 20*time.Millisecond, "the versions past the newest three never went")

	h := &keyringHandler{s}
	newest, err := h.Key(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: r}))
	require.NoError(t, err)
	assert.EqualValues(t, 5, newest.Msg.GetVersion())
	_, err = h.Key(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: r, Version: 1}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// A key named below another is its own key, not one of its versions.
	require.True(t, storeKey(t, s, ref("vault", "shop", "prod", "nested"), ring, newKey(t)).GetStored())
	all, err := versions(s.storage, r)
	require.NoError(t, err)
	assert.Len(t, all, 3)
}

// A write refused as unavailable, leadership having moved under it, is sent again, as
// the keyring's clients do.
func TestAWriteOffTheLeaderIsMadeOnTheLeader(t *testing.T) {
	c := newCluster(t, 3)
	ring := c.awaitRing()

	key := newKey(t)
	public, err := publicOf(ring)
	require.NoError(t, err)
	// Stored says what one write did only when the network carried it intact: a send
	// it faulted may have stored the key, and the send after answers with that.
	var (
		r      *keyringv1.KeyRef
		stored *keyringv1.Stored
	)
	for run := 0; ; run++ {
		r = ref("cm", "acme", strconv.Itoa(run))
		w, err := tdh.Wrap(public, key, aad(r, ring.GetId()))
		require.NoError(t, err)
		before := c.faults()
		res, err := rpctest.Again(t, func() (*connect.Response[keyringv1.Stored], error) {
			return (&keyringHandler{c.follower()}).Store(t.Context(), connect.NewRequest(&keyringv1.StoreRequest{Ref: r, Ring: ring.GetId(), R: w.R, Encrypted: w.WrappedDEK}))
		})
		require.NoError(t, err, "a write off the leader was never made")
		stored = res.Msg
		require.EqualValues(t, 1, stored.GetNewest().GetVersion())
		if c.faults() == before {
			break
		}
	}
	require.True(t, stored.GetStored())
	var k *keyringv1.StoredKey
	require.Eventually(t, func() bool {
		var err error
		k, err = version(c.leader().storage, r, 0, "")
		return err == nil && bytes.Equal(stored.GetNewest().GetEncrypted(), k.GetEncrypted())
	}, 10*time.Second, 20*time.Millisecond, "the leader of the moment never held the write")

	release := &keyringv1.KeyRequest{Ref: r, Version: k.GetVersion(), Copy: k.GetCopy()}
	require.NoError(t, rpctest.Sent(t, func() error {
		_, err := (&keyringHandler{c.follower()}).Release(t.Context(), connect.NewRequest(release))
		return err
	}), "a release off the leader was never made")
	require.Eventually(t, func() bool {
		for _, s := range c.live() {
			if _, held, err := leaseAt(s.storage, leaseOf(pathOf(k))); err != nil || !held {
				return false
			}
		}
		return true
	}, 30*time.Second, 20*time.Millisecond, "a release off the leader left no lease")

	// A write already sent on once is refused rather than chasing leadership, by a
	// node that does not lead: run until the node led at no point of the step.
	sent := connect.NewRequest(&keyringv1.StoreRequest{Ref: r, Ring: ring.GetId(), R: []byte("r"), Encrypted: []byte("e")})
	sent.Header().Set(sentHeader, "1")
	for {
		s := c.follower()
		before, leads := leadership(s)
		if leads {
			continue
		}
		_, err = (&keyringHandler{s}).Store(t.Context(), sent)
		if after, _ := leadership(s); after == before {
			break
		}
	}
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestTheHandlersRefuseWhatTheyCannotUse(t *testing.T) {
	c := newCluster(t, 1)
	ring := c.awaitRing()
	h := &keyringHandler{c.leader()}
	ctx := t.Context()

	for _, bad := range []*keyringv1.KeyRef{nil, {Owner: "o"}, {Name: []string{"n"}}, {Owner: "o", Name: []string{""}}, {Owner: "o", Name: []string{"a/b"}}, {Owner: "o/x", Name: []string{"n"}}, {Owner: "o", Name: []string{".."}}} {
		_, err := h.Store(ctx, connect.NewRequest(&keyringv1.StoreRequest{Ref: bad, Ring: ring.GetId(), R: []byte("r"), Encrypted: []byte("e")}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", bad)
		_, err = h.Key(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: bad}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		_, err = h.Partial(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: bad}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		_, err = h.Release(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: bad, Version: 1, Copy: strings.Repeat("0", 2*copyBytes)}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}
	_, err := h.Store(ctx, connect.NewRequest(&keyringv1.StoreRequest{Ref: ref("k"), Ring: ring.GetId()}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "no encrypted key")
	_, err = h.Store(ctx, connect.NewRequest(&keyringv1.StoreRequest{Ref: ref("k"), Ring: "no-such-ring", R: []byte("r"), Encrypted: []byte("e")}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = h.Partial(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: ref("absent")}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	health, err := h.Health(ctx, connect.NewRequest(&keyringv1.Empty{}))
	require.NoError(t, err)
	assert.True(t, health.Msg.GetHealthy())

	d := &dealerHandler{c.leader()}
	_, err = d.Replay(ctx, connect.NewRequest(&keyringv1.ReplayRequest{Ring: ring.GetId()}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a local call names no caller")
	_, err = d.Contribute(ctx, connect.NewRequest(&keyringv1.Contribution{Round: "x"}))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	require.NoError(t, c.srvs[0].Close())
	_, err = h.Store(ctx, connect.NewRequest(&keyringv1.StoreRequest{Ref: ref("k")}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	_, err = h.Release(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: ref("k")}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	_, err = d.Contribute(ctx, connect.NewRequest(&keyringv1.Contribution{}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.NoError(t, c.srvs[0].Close(), "closing twice is nothing")
}

func TestTheRingsOnOfferAreThoseThisNodeHolds(t *testing.T) {
	c := newCluster(t, 2)
	ring := c.awaitRing()
	h := &keyringHandler{c.srvs[0]}

	// Newest first; a ring made before the second node was found may still be on
	// offer until nothing uses it and it retires.
	got, err := h.Rings(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
	require.NoError(t, err)
	require.NotEmpty(t, got.Msg.GetRings())
	r := got.Msg.GetRings()[0]
	assert.Equal(t, ring.GetId(), r.GetId())
	assert.EqualValues(t, 2, r.GetLive())
	assert.GreaterOrEqual(t, r.GetAge(), int64(0))
	assert.Equal(t, ring.GetPublic(), r.GetPublic())
}

func TestANewRingWhenTheRosterChanges(t *testing.T) {
	c := newCluster(t, 2)
	first := c.awaitRing()

	c.grow()
	second := c.awaitRing()
	assert.Greater(t, second.GetEpoch(), first.GetEpoch())
	assert.Len(t, second.GetPeers(), 3)
	assert.EqualValues(t, 2, second.GetThreshold())

	// Losing a peer makes one over who is left.
	c.stop(2)
	third := c.awaitRing()
	assert.Greater(t, third.GetEpoch(), second.GetEpoch())
	assert.Len(t, third.GetPeers(), 2)
}

func TestANewRingWhenTheNewestAgesOut(t *testing.T) {
	clock := newFakeClock()
	c := newCluster(t, 2, WithRingEvery(time.Hour), withClock(clock))
	first := c.awaitRing()

	for range 5 {
		require.NoError(t, c.leader().reconcile(t.Context()))
	}
	all, err := rings(c.leader().storage)
	require.NoError(t, err)
	require.Len(t, all, 1, "a young ring was replaced")

	clock.advance(time.Hour)
	var second *keyringv1.StoredRing
	require.Eventually(t, func() bool {
		all, err := rings(c.leader().storage)
		if err != nil || len(all) == 0 || all[0].GetId() == first.GetId() {
			return false
		}
		second = all[0]
		return true
	}, 30*time.Second, 20*time.Millisecond)
	assert.Equal(t, first.GetPeers(), second.GetPeers(), "the same roster, so age made it")
	assert.NotEqual(t, first.GetPublic(), second.GetPublic(), "a new ring is generated, never reshared")
}

func TestARingNoKeyUsesIsRetiredAndItsSharesDropped(t *testing.T) {
	clock := newFakeClock()
	c := newCluster(t, 2, WithRingEvery(time.Hour), WithMinInterval(0), withClock(clock))
	first := c.awaitRing()
	stored := storeKey(t, c.leader(), ref("cm", "domain"), first, newKey(t))

	clock.advance(time.Hour)
	require.Eventually(t, func() bool {
		all, err := rings(c.leader().storage)
		return err == nil && len(all) == 2
	}, 30*time.Second, 20*time.Millisecond, "no second ring")

	// The first ring is still in use, so it stays.
	for range 3 {
		require.NoError(t, c.leader().reconcile(t.Context()))
	}
	_, err := ring(c.leader().storage, first.GetId())
	require.NoError(t, err, "a ring a key is encrypted to was retired")

	// Released, and its lease passed with no use, the key goes, and its ring with it.
	k := stored.GetNewest()
	require.NoError(t, rpctest.Sent(t, func() error {
		_, err := (&keyringHandler{c.leader()}).Release(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: k.GetRef(), Version: k.GetVersion(), Copy: k.GetCopy()}))
		return err
	}))
	clock.advance(defaultLease)
	require.Eventually(t, func() bool {
		gone, err := retired(c.leader().storage, first.GetId())
		if err != nil || !gone {
			return false
		}
		for _, s := range c.live() {
			if _, err := s.local.Get(t.Context(), first.GetId()); err == nil {
				return false
			}
		}
		return true
	}, 30*time.Second, 20*time.Millisecond, "the unused ring was not retired, or a peer kept its share")
	_, err = ring(c.leader().storage, first.GetId())
	require.ErrorIs(t, err, ErrNotFound)

	// And nothing is stored to it any more: a client offered it before it went
	// picks another.
	public, err := publicOf(first)
	require.NoError(t, err)
	w, err := tdh.Wrap(public, newKey(t), aad(ref("late"), first.GetId()))
	require.NoError(t, err)
	err = rpctest.Sent(t, func() error {
		_, err := (&keyringHandler{c.leader()}).Store(t.Context(), connect.NewRequest(&keyringv1.StoreRequest{Ref: ref("late"), Ring: first.GetId(), R: w.R, Encrypted: w.WrappedDEK}))
		return err
	})
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestARoundNeverRecordedIsRetiredAndItsSharesDropped(t *testing.T) {
	clock := newFakeClock()
	c := newCluster(t, 1, withClock(clock))
	ring := c.awaitRing()
	leader := c.leader()
	ctx := t.Context()

	// The state a leader that lost the role mid-round leaves: a round on record, and
	// a share of it on a peer.
	share, err := leader.local.Get(ctx, ring.GetId())
	require.NoError(t, err)
	require.NoError(t, leader.local.Put(ctx, "orphan", share))
	started, err := (&keyringv1.StoredRound{Id: "orphan", Epoch: 99, Peers: []string{leader.self()}, StartedAt: clock.Now().UnixNano()}).MarshalVT()
	require.NoError(t, err)
	require.NoError(t, leader.storage.Write(Write{Key: roundPrefix + "orphan", Value: started}))

	// Young, it may yet finish.
	require.NoError(t, leader.reconcile(ctx))
	gone, err := retired(leader.storage, "orphan")
	require.NoError(t, err)
	require.False(t, gone, "a round still within its time was retired")

	clock.advance(2 * defaultRoundTimeout)
	require.Eventually(t, func() bool {
		gone, err := retired(leader.storage, "orphan")
		if err != nil || !gone {
			return false
		}
		_, err = leader.local.Get(ctx, "orphan")
		return err != nil
	}, 30*time.Second, 20*time.Millisecond, "an abandoned round was not retired, or its share kept")
	keys, err := leader.storage.Keys(roundPrefix)
	require.NoError(t, err)
	assert.Empty(t, keys, "the round's record was not cleared")

	// A round record that does not decode is reported, never acted on.
	require.NoError(t, leader.storage.Write(Write{Key: roundPrefix + "garbled", Value: []byte{0xff, 0xff}}))
	require.Error(t, leader.abandon())
}

func TestALostShareIsRebuiltFromTheOtherPeers(t *testing.T) {
	c := newCluster(t, 3)
	ring := c.awaitRing()
	lost := c.follower()
	want, err := lost.local.Get(t.Context(), ring.GetId())
	require.NoError(t, err)

	require.NoError(t, lost.local.Delete(t.Context(), ring.GetId()))
	require.Eventually(t, func() bool {
		got, err := lost.local.Get(t.Context(), ring.GetId())
		return err == nil && got.Value.IsEqual(want.Value)
	}, 30*time.Second, 20*time.Millisecond, "the lost share was not rebuilt")
}

func TestReplayAnswersOnlyAPeerAboutItself(t *testing.T) {
	c := newCluster(t, 2)
	ring := c.awaitRing()
	s := c.srvs[0]
	other := c.srvs[1].self()

	_, err := s.replay(ring.GetId(), other)
	require.NoError(t, err)
	_, err = s.replay(ring.GetId(), s.self())
	require.ErrorContains(t, err, "never goes over the wire")
	_, err = s.replay(ring.GetId(), "somebody-else")
	require.ErrorContains(t, err, "not a peer")
	_, err = s.replay("no-such-ring", other)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestTheOptionsRefuseWhatTheyCannotUse(t *testing.T) {
	for _, o := range []Option{WithMaxVersions(1), WithMinInterval(-1), WithRingEvery(-1), WithReconcileEvery(0), withRoundTimeout(0)} {
		_, err := resolve([]Option{o})
		assert.Error(t, err)
	}
	o, err := resolve(nil)
	require.NoError(t, err)
	assert.Equal(t, defaultMaxVersions, o.maxVersions)
	assert.Equal(t, defaultMinInterval, o.minInterval)
	assert.Equal(t, defaultRingEvery, o.ringEvery)
	assert.Equal(t, defaultLifetime, o.lifetime)
	assert.Equal(t, defaultLease, o.lease)
	assert.Greater(t, defaultLease, time.Hour+10*time.Minute, "a lease shorter than a client's rotation interval and hot keys")

	for _, refused := range [][]Option{
		{WithKeyLifetime(0)},
		{WithReleaseLease(0)},
		{WithKeyLifetime(time.Hour), WithReleaseLease(time.Hour)},
		{WithReleaseLease(defaultLifetime)},
		Config{Lifetime: time.Hour}.options(),
	} {
		_, err := resolve(refused)
		assert.Error(t, err, "a lease not shorter than a key's lifetime")
	}
	o, err = resolve(Config{Lifetime: 48 * time.Hour, Lease: 2 * time.Hour}.options())
	require.NoError(t, err)
	assert.Equal(t, 48*time.Hour, o.lifetime)
	assert.Equal(t, 2*time.Hour, o.lease)
}

// A node's section sets its keys' lifetime and lease, and one whose lease is not
// shorter than the lifetime is refused.
func TestTheSectionSetsTheLifetimeAndTheLease(t *testing.T) {
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	m := &machine{Node: p, root: t.TempDir(), Served: &service.Served{}}
	m.config = func(into any) error {
		into.(*Config).Lifetime, into.(*Config).Lease = 48*time.Hour, 2*time.Hour
		return nil
	}
	s, err := New(m)
	require.NoError(t, err)
	assert.Equal(t, 2*time.Hour, s.(*server).o.lease)
	m.config = func(into any) error {
		into.(*Config).Lease = defaultLifetime
		return nil
	}
	_, err = New(m)
	assert.Error(t, err)
}

func TestThresholdSurvivesLosingOne(t *testing.T) {
	for n, want := range map[int]uint{1: 1, 2: 1, 3: 2, 4: 3, 5: 3, 7: 4} {
		peers := make([]string, n)
		assert.Equal(t, want, thresholdFor(peers), "%d peers", n)
	}
}
