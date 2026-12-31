package keyring

import (
	"crypto/rand"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/cloudflare/circl/secretsharing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

const (
	testLifetime = 10 * time.Hour
	testLease    = time.Hour
)

// leased is a keyring over memory, timed by hand, that has swept once since it came
// to lead, and holds one ring.
type leased struct {
	srv   *server
	s     *memStorage
	clock *fakeClock
	ring  *keyringv1.StoredRing
}

func newLeased(t *testing.T) *leased {
	t.Helper()
	s := newMemStorage()
	srv := idle(t, s)
	clock := newFakeClock()
	srv.clock, srv.lifetime, srv.lease, srv.minInterval = clock, testLifetime, testLease, 0
	l := &leased{srv: srv, s: s, clock: clock, ring: aRing(t, s, "a", "p1")}
	require.NoError(t, srv.sweep())
	return l
}

// stored is a new version of r stored in the ring.
func (l *leased) stored(t *testing.T, r *keyringv1.KeyRef) *keyringv1.StoredKey {
	t.Helper()
	w := wrapped(t, l.ring.GetPublic(), r, l.ring.GetId())
	res, err := l.srv.store(&keyringv1.StoreRequest{Ref: r, Ring: l.ring.GetId(), R: w.R, Encrypted: w.WrappedDEK})
	require.NoError(t, err)
	return res.GetNewest()
}

func (l *leased) release(t *testing.T, k *keyringv1.StoredKey) {
	t.Helper()
	_, err := (&keyringHandler{l.srv}).Release(t.Context(), connect.NewRequest(named(k)))
	require.NoError(t, err)
}

func (l *leased) lease(t *testing.T, k *keyringv1.StoredKey) (*keyringv1.Lease, bool) {
	t.Helper()
	got, held, err := leaseAt(l.s, leaseOf(pathOf(k)))
	require.NoError(t, err)
	return got, held
}

func (l *leased) holds(t *testing.T, k *keyringv1.StoredKey) bool {
	t.Helper()
	_, err := storedKey(l.s, pathOf(k))
	if errors.Is(err, ErrNotFound) {
		return false
	}
	require.NoError(t, err)
	return true
}

func named(k *keyringv1.StoredKey) *keyringv1.KeyRequest {
	return &keyringv1.KeyRequest{Ref: k.GetRef(), Version: k.GetVersion(), Copy: k.GetCopy()}
}

// A released copy nobody uses goes once its lease ends, with its lease, and its
// ring with it; until then it stays.
func TestAReleasedCopyNobodyUsesGoesWhenItsLeaseEnds(t *testing.T) {
	l := newLeased(t)
	k := l.stored(t, ref("k"))
	l.release(t, k)
	got, held := l.lease(t, k)
	require.True(t, held)
	now := l.clock.Now().UnixNano()
	assert.Equal(t, now, got.GetReleasedAt())
	assert.Equal(t, now+testLease.Nanoseconds(), got.GetUntil())

	l.clock.advance(testLease - time.Nanosecond)
	require.NoError(t, l.srv.sweep())
	assert.True(t, l.holds(t, k), "a copy went before its lease ended")

	newer := aRing(t, l.s, "b", "p1")
	newer.Epoch = 2
	data, err := newer.MarshalVT()
	require.NoError(t, err)
	require.NoError(t, l.s.Write(Write{Key: ringPrefix + "b", Value: data}))
	l.clock.advance(time.Nanosecond)
	require.NoError(t, l.srv.sweep())
	assert.False(t, l.holds(t, k), "a copy outlived a lease with no use")
	_, held = l.lease(t, k)
	assert.False(t, held, "a lease outlived its copy")
	require.NoError(t, l.srv.retire())
	gone, err := retired(l.s, l.ring.GetId())
	require.NoError(t, err)
	assert.True(t, gone, "a ring stayed once its last copy went")
}

// Any use of a released copy before its lease ends ends the lease, and the copy
// stays however long after: a Key read naming it, the newest resolved to it, a
// Partial of it, and a Store answering with it.
func TestAUseDuringTheLeaseKeepsTheCopy(t *testing.T) {
	uses := map[string]func(t *testing.T, l *leased, k *keyringv1.StoredKey){
		"key": func(t *testing.T, l *leased, k *keyringv1.StoredKey) {
			_, err := (&keyringHandler{l.srv}).Key(t.Context(), connect.NewRequest(named(k)))
			require.NoError(t, err)
		},
		"newest": func(t *testing.T, l *leased, k *keyringv1.StoredKey) {
			got, err := (&keyringHandler{l.srv}).Key(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: k.GetRef()}))
			require.NoError(t, err)
			require.Equal(t, k.GetCopy(), got.Msg.GetCopy())
		},
		"partial": func(t *testing.T, l *leased, k *keyringv1.StoredKey) {
			id, err := tdh.ParticipantID("self")
			require.NoError(t, err)
			require.NoError(t, l.srv.local.Put(t.Context(), l.ring.GetId(), secretsharing.Share{ID: id, Value: tdh.Group.RandomNonZeroScalar(rand.Reader)}))
			_, err = (&keyringHandler{l.srv}).Partial(t.Context(), connect.NewRequest(named(k)))
			require.NoError(t, err)
		},
		"store": func(t *testing.T, l *leased, k *keyringv1.StoredKey) {
			l.srv.minInterval = time.Hour
			again := l.stored(t, k.GetRef())
			require.True(t, proto.Equal(k, again), "a store inside the interval answered with another copy")
		},
	}
	for name, use := range uses {
		t.Run(name, func(t *testing.T) {
			l := newLeased(t)
			k := l.stored(t, ref("k"))
			l.release(t, k)
			l.clock.advance(testLease / 2)
			use(t, l, k)
			_, held := l.lease(t, k)
			require.False(t, held, "a use left the lease")
			l.clock.advance(2 * testLease)
			require.NoError(t, l.srv.sweep())
			assert.True(t, l.holds(t, k), "a copy used during its lease went")
		})
	}
}

// A release names one copy; one already on a lease keeps it; a lease never runs
// past its copy's expiry, when the copy goes, used or not.
func TestALeaseIsOnceAndNeverPastExpiry(t *testing.T) {
	l := newLeased(t)
	k := l.stored(t, ref("k"))
	l.release(t, k)
	first, _ := l.lease(t, k)
	l.clock.advance(time.Minute)
	l.release(t, k)
	again, _ := l.lease(t, k)
	assert.True(t, proto.Equal(first, again), "a second release moved the lease")

	late := l.stored(t, ref("late"))
	l.clock.advance(testLifetime - testLease/2)
	l.release(t, late)
	got, held := l.lease(t, late)
	require.True(t, held)
	assert.Equal(t, late.GetExpiresAt(), got.GetUntil(), "a lease ran past expiry")
}

// A copy expires lifetime after it is stored, used or not, on a lease or not. Once
// less than a lease of its life is left it is no longer named the newest, though a
// read naming it answers until it goes.
func TestACopyExpiresUsedOrNot(t *testing.T) {
	l := newLeased(t)
	h := &keyringHandler{l.srv}
	k := l.stored(t, ref("k"))
	assert.Equal(t, k.GetStoredAt()+testLifetime.Nanoseconds(), k.GetExpiresAt())
	assert.EqualValues(t, 1, k.GetMembers())

	l.clock.advance(testLifetime - testLease)
	_, err := h.Key(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: k.GetRef()}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a copy with a lease of life left was named the newest")
	_, err = h.Key(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: k.GetRef(), Version: 1}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = h.Key(t.Context(), connect.NewRequest(named(k)))
	require.NoError(t, err, "a copy named does not answer before it expires")
	require.NoError(t, l.srv.sweep())
	assert.True(t, l.holds(t, k))

	l.clock.advance(testLease)
	_, err = h.Key(t.Context(), connect.NewRequest(named(k)))
	require.NoError(t, err)
	require.NoError(t, l.srv.sweep())
	assert.False(t, l.holds(t, k), "an expired copy outlived the sweep")

	// A store once every copy went keeps a new copy.
	next := l.stored(t, k.GetRef())
	assert.NotEqual(t, k.GetCopy(), next.GetCopy())
	assert.True(t, l.holds(t, next))
}

// Every open lease runs a whole lease from when the newest ring's peers last
// changed, or this node came to lead: nodes rejoining get a whole lease to show a
// use, whatever was left of it.
func TestOpenLeasesRestartWhenTheRosterChangesOrALeaderComes(t *testing.T) {
	l := newLeased(t)
	k := l.stored(t, ref("k"))
	l.release(t, k)
	first, _ := l.lease(t, k)

	l.clock.advance(testLease / 2)
	rejoined := aRing(t, l.s, "b", "p1", "p2")
	rejoined.Epoch = 2
	data, err := rejoined.MarshalVT()
	require.NoError(t, err)
	require.NoError(t, l.s.Write(Write{Key: ringPrefix + "b", Value: data}))
	require.NoError(t, l.srv.sweep())
	got, _ := l.lease(t, k)
	assert.Equal(t, first.GetReleasedAt(), got.GetReleasedAt())
	assert.Equal(t, l.clock.Now().Add(testLease).UnixNano(), got.GetUntil(), "a lease did not restart when the roster changed")

	l.clock.advance(testLease / 2)
	l.srv.notLeading()
	require.NoError(t, l.srv.sweep())
	got, _ = l.lease(t, k)
	assert.Equal(t, l.clock.Now().Add(testLease).UnixNano(), got.GetUntil(), "a lease did not restart when this node came to lead")

	l.clock.advance(testLease - time.Nanosecond)
	require.NoError(t, l.srv.sweep())
	assert.True(t, l.holds(t, k))
	l.clock.advance(time.Nanosecond)
	require.NoError(t, l.srv.sweep())
	assert.False(t, l.holds(t, k))
}

// A use served by a node that does not lead reaches the leader, which ends the
// lease, for a read and a partial alike.
func TestAUseOnAFollowerEndsTheLeaseOnTheLeader(t *testing.T) {
	clock := newFakeClock()
	c := newCluster(t, 3, withClock(clock))
	ring := c.awaitRing()
	for i, use := range []string{"key", "partial"} {
		r := ref("k", fmt.Sprint(i))
		k := storeKey(t, c.leader(), r, ring, newKey(t)).GetNewest()
		require.Eventually(t, func() bool {
			_, err := (&keyringHandler{c.leader()}).Release(t.Context(), connect.NewRequest(named(k)))
			return err == nil
		}, 30*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			// Each step reads the leader it finds then: leadership may move between
			// steps, and a follower that has not applied the lease yet writes nothing.
			leader, f := leaderAndFollower(c)
			if leader == nil || f == nil {
				return false
			}
			var err error
			switch use {
			case "key":
				_, err = (&keyringHandler{f}).Key(t.Context(), connect.NewRequest(named(k)))
			case "partial":
				_, err = (&keyringHandler{f}).Partial(t.Context(), connect.NewRequest(named(k)))
			}
			if err != nil {
				return false
			}
			_, held, err := leaseAt(leader.storage, leaseOf(pathOf(k)))
			return err == nil && !held
		}, 30*time.Second, 50*time.Millisecond, "a %s on a follower never ended the lease on the leader", use)
	}
}

// leaderAndFollower is the node leading now and one that does not, either nil when
// there is none, without failing: for a step inside a wait.
func leaderAndFollower(c *cluster) (leader, follower *server) {
	for _, s := range c.live() {
		if s.storage.Leading() {
			leader = s
		} else {
			follower = s
		}
	}
	return leader, follower
}

// Leases across a split of groups formed apart: a release on one side with none on
// the other restarts when the sides rejoin, and goes a whole lease after; a copy
// released then used on the other side is kept; a copy released and swept on one
// side while the other uses its own stays gone, and takes nothing of the other's.
func TestLeasesAcrossASplit(t *testing.T) {
	clock := &fakeClock{at: time.Now()}
	c := newCluster(t, 0, withClock(clock))
	a, b := c.apart(), c.apart()
	ringA, ringB := soleRing(t, a), soleRing(t, b)
	releaseOn := func(s *server, k *keyringv1.StoredKey) {
		t.Helper()
		_, err := (&keyringHandler{s}).Release(t.Context(), connect.NewRequest(named(k)))
		require.NoError(t, err)
	}
	onlyA := storeKey(t, a, ref("only-a"), ringA, newKey(t)).GetNewest()
	sweptA := storeKey(t, a, ref("swept-a"), ringA, newKey(t)).GetNewest()
	usedB := storeKey(t, b, ref("used-b"), ringB, newKey(t)).GetNewest()

	// Swept on A while the split lasts; B keeps using its own copy.
	releaseOn(a, sweptA)
	clock.advance(defaultLease)
	require.Eventually(t, func() bool {
		_, err := storedKey(a.storage, pathOf(sweptA))
		return errors.Is(err, ErrNotFound)
	}, 30*time.Second, 20*time.Millisecond, "a copy released on one side outlived its lease there")
	_, err := (&keyringHandler{b}).Key(t.Context(), connect.NewRequest(named(usedB)))
	require.NoError(t, err)

	// Released on A, with none on B; released then used on B.
	releaseOn(a, onlyA)
	releaseOn(b, usedB)
	_, err = (&keyringHandler{b}).Key(t.Context(), connect.NewRequest(named(usedB)))
	require.NoError(t, err)
	before, held, err := leaseAt(a.storage, leaseOf(pathOf(onlyA)))
	require.NoError(t, err)
	require.True(t, held)
	clock.advance(defaultLease * 9 / 10)

	c.heal()
	c.awaitRing()
	healed := clock.Now()
	require.Eventually(t, func() bool {
		for _, s := range c.srvs {
			l, held, err := leaseAt(s.storage, leaseOf(pathOf(onlyA)))
			if err != nil || !held || l.GetUntil() <= before.GetUntil() {
				return false
			}
		}
		return true
	}, 30*time.Second, 20*time.Millisecond, "the lease released apart never restarted once the sides rejoined")
	for j, s := range c.srvs {
		_, err := storedKey(s.storage, pathOf(sweptA))
		assert.ErrorIs(t, err, ErrNotFound, "node %d: a copy swept apart came back", j)
		_, held, err := leaseAt(s.storage, leaseOf(pathOf(sweptA)))
		require.NoError(t, err)
		assert.False(t, held, "node %d: a lease of a copy swept apart came back", j)
		_, held, err = leaseAt(s.storage, leaseOf(pathOf(usedB)))
		require.NoError(t, err)
		assert.False(t, held, "node %d: a lease a use ended apart came back", j)
	}

	// Half a lease after the sides rejoined is past the lease released apart, and
	// short of the one it restarted to: the copy is kept.
	clock.advance(defaultLease / 2)
	require.Greater(t, clock.Now().UnixNano(), before.GetUntil())
	for j, s := range c.srvs {
		assert.True(t, holds(s, onlyA), "node %d: a lease released apart ended before a whole lease after the sides rejoined", j)
	}
	// A leader coming meanwhile restarts the lease again: the clock goes to where the
	// lease ends now.
	clock.advance(defaultLease/2 + time.Second)
	require.Eventually(t, func() bool {
		if leader, _ := leaderAndFollower(c); leader != nil {
			if l, held, err := leaseAt(leader.storage, leaseOf(pathOf(onlyA))); err == nil && held {
				if wait := time.Unix(0, l.GetUntil()).Sub(clock.Now()); wait > 0 {
					clock.advance(wait)
				}
			}
		}
		for _, s := range c.srvs {
			if _, err := storedKey(s.storage, pathOf(onlyA)); !errors.Is(err, ErrNotFound) {
				return false
			}
		}
		return true
	}, 30*time.Second, 20*time.Millisecond, "a copy released apart outlived a whole lease after the sides rejoined at %s", healed)
	for j, s := range c.srvs {
		assert.True(t, holds(s, usedB), "node %d: a copy used during its lease went", j)
	}
}

// step is one point of an ordering: a caller's use of the copy, the leader's sweep,
// or the time its lease, or its life, ends.
type step string

const (
	stepUse   step = "use"
	stepSweep step = "sweep"
	stepEnd   step = "end"
)

// orders is every order of points.
func orders(points []step) [][]step {
	if len(points) <= 1 {
		return [][]step{points}
	}
	var out [][]step
	for i, p := range points {
		rest := append(append([]step{}, points[:i]...), points[i+1:]...)
		for _, o := range orders(rest) {
			out = append(out, append([]step{p}, o...))
		}
	}
	return out
}

// copyModel is what the keyring promises of one copy: a released copy goes at a
// sweep at or after its lease's end, unless used before; an expired copy goes at
// the next sweep, used or not; a use of a copy gone finds nothing.
type copyModel struct {
	held, leased bool
	end          time.Time
	expiring     bool
}

func (m *copyModel) apply(s step, now time.Time) (found bool) {
	switch s {
	case stepUse:
		if m.held && !m.expiring {
			m.leased = false
		}
		return m.held
	case stepSweep:
		if m.held && !now.Before(m.end) && (m.leased || m.expiring) {
			m.held, m.leased = false, false
		}
	}
	return true
}

// Release, use and sweep race the lease's end, and a copy's expiry, in every order
// of their points, the clock moved by testing/synctest; each run is checked against
// the copy's model, a last sweep after all of them included.
func TestOrderingsOfUseSweepAndTheEndOfALeaseOrALife(t *testing.T) {
	for _, expiring := range []bool{false, true} {
		for _, points := range [][]step{{stepUse, stepSweep, stepEnd}, {stepSweep, stepEnd}} {
			for _, order := range orders(points) {
				t.Run(fmt.Sprintf("expiring=%t/%v", expiring, order), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						s := newMemStorage()
						srv := &server{storage: s, clock: systemClock{}, lifetime: testLifetime, lease: testLease, maxVersions: defaultMaxVersions}
						ring := aRing(t, s, "a", "p1")
						require.NoError(t, srv.sweep())
						w := wrapped(t, ring.GetPublic(), ref("k"), ring.GetId())
						res, err := srv.store(&keyringv1.StoreRequest{Ref: ref("k"), Ring: ring.GetId(), R: w.R, Encrypted: w.WrappedDEK})
						require.NoError(t, err)
						k := res.GetNewest()
						m := &copyModel{held: true, expiring: expiring}
						if expiring {
							m.end = time.Unix(0, k.GetExpiresAt())
						} else {
							require.NoError(t, srv.release(named(k)))
							m.leased, m.end = true, time.Now().Add(testLease)
						}
						run := func(p step) {
							switch p {
							case stepEnd:
								if wait := time.Until(m.end); wait > 0 {
									time.Sleep(wait)
								}
								return
							case stepUse:
								_, err := srv.read(t.Context(), named(k), false)
								want := m.apply(p, time.Now())
								assert.Equal(t, want, err == nil, "use: %v", err)
							case stepSweep:
								require.NoError(t, srv.sweep())
								m.apply(p, time.Now())
							}
							time.Sleep(time.Minute)
						}
						for _, p := range order {
							run(p)
						}
						run(stepSweep)
						_, err = storedKey(s, pathOf(k))
						assert.Equal(t, m.held, err == nil, "after %v the copy is held: %v", order, err)
						_, leaseHeld, err := leaseAt(s, leaseOf(pathOf(k)))
						require.NoError(t, err)
						assert.Equal(t, m.leased, leaseHeld, "after %v the lease is held", order)
					})
				})
			}
		}
	}
}
