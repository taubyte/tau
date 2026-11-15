package placement

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
)

// told is the keys commits named.
type told struct {
	mu   sync.Mutex
	keys []string
}

func (t *told) Changed(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.keys = append(t.keys, key)
}

func (*told) Reset() {}

// take is what was named since the last take.
func (t *told) take() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.keys
	t.keys = nil
	slices.Sort(out)
	return out
}

// testClock is a clock a test moves.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func newStore(t *testing.T) (*store, *told, *testClock) {
	t.Helper()
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	var keys told
	db, err := raftsql.Open(t.Context(), raftsql.Config{Root: t.TempDir(), Name: Descriptor.Name, Protocol: Protocol, Groups: raft.MockGroups{}, Host: p.Host(), Changes: &keys})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	clock := &testClock{at: time.Unix(1_800_000_000, 0)}
	return &store{db: db, now: clock.now}, &keys, clock
}

func advised(t *testing.T, s *store, service, resource string, n int) ([]candidate, protocolcache.Depends) {
	t.Helper()
	var d protocolcache.Depends
	cs, err := s.advise(t.Context(), service, resource, n, &d)
	require.NoError(t, err)
	return cs, d
}

// Before anything reported, there is nothing to read and nothing stale.
func TestAStoreNobodyReportedToHoldsNothing(t *testing.T) {
	s, _, clock := newStore(t)
	cs, d := advised(t, s, "worker", "r", 3)
	require.Empty(t, cs)
	require.True(t, d.Covers(placementKey("worker", "r")), "an empty answer is bound to who holds the resource")
	require.True(t, d.Covers(reportKey("worker", "anyone")), "and to every node's room")
	_, ok, err := s.roomOf(t.Context(), "a", "worker")
	require.NoError(t, err)
	require.False(t, ok)
	stale, err := s.staleSince(t.Context(), clock.now())
	require.NoError(t, err)
	require.Empty(t, stale)
}

// A report names what it changed and nothing else: a room that moved less than a
// step is not written, and a placement held already is not named again.
func TestAReportNamesOnlyWhatItChanged(t *testing.T) {
	ctx := t.Context()
	s, keys, _ := newStore(t)
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.5, placements: []string{"r1", "r2"}}))
	require.Equal(t, []string{placementKey("worker", "r1"), placementKey("worker", "r2"), reportKey("worker", "a")}, keys.take())

	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.52, placements: []string{"r1", "r2"}}))
	require.Empty(t, keys.take(), "a room that moved less than a step, and the same placements, told readers")

	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.9, placements: []string{"r2", "r3"}}))
	require.Equal(t, []string{placementKey("worker", "r1"), placementKey("worker", "r3"), reportKey("worker", "a")}, keys.take())
	room, ok, err := s.roomOf(ctx, "a", "worker")
	require.NoError(t, err)
	require.True(t, ok)
	require.InDelta(t, 0.9, room, 1e-9)

	cs, _ := advised(t, s, "worker", "r1", 3)
	require.Equal(t, []candidate{{peer: "a", room: 0.9}}, cs, "a placement no longer reported is still held")
}

// Advice names those holding the resource first, by room, then the others by room,
// at most n.
func TestAdviceNamesHoldersFirstThenRoom(t *testing.T) {
	ctx := t.Context()
	s, _, _ := newStore(t)
	for _, r := range []report{
		{peer: "a", service: "worker", room: 0.2, placements: []string{"r"}},
		{peer: "b", service: "worker", room: 0.7, placements: []string{"r"}},
		{peer: "c", service: "worker", room: 0.9},
		{peer: "d", service: "worker", room: 0.4},
		{peer: "e", service: "gateway", room: 1, placements: []string{"r"}},
	} {
		require.NoError(t, s.keep(ctx, r))
	}
	cs, _ := advised(t, s, "worker", "r", 3)
	require.Equal(t, []candidate{{peer: "b", holds: true, room: 0.7}, {peer: "a", holds: true, room: 0.2}, {peer: "c", room: 0.9}}, cs)
	cs, _ = advised(t, s, "worker", "r", 1)
	require.Equal(t, []candidate{{peer: "b", holds: true, room: 0.7}}, cs, "n was not a cap")
	cs, _ = advised(t, s, "worker", "elsewhere", 5)
	require.Equal(t, []string{"c", "b", "d", "a"}, peersOf(cs), "a resource nobody holds is any node of the service")
}

func peersOf(cs []candidate) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.peer)
	}
	return out
}

// A report marks its service heard; one that stops reporting goes stale, and
// forgetting it names everything it held.
func TestAServiceThatStopsReportingGoesStaleAndIsForgotten(t *testing.T) {
	ctx := t.Context()
	s, keys, clock := newStore(t)
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.5, placements: []string{"r"}}))
	require.NoError(t, s.keep(ctx, report{peer: "b", service: "worker", room: 0.5}))
	keys.take()
	clock.advance(time.Minute)
	require.NoError(t, s.seen(ctx, "b", "worker"))
	require.Empty(t, keys.take(), "being heard from told readers")

	stale, err := s.staleSince(ctx, clock.now().Add(-time.Second))
	require.NoError(t, err)
	require.Len(t, stale, 1)
	require.Equal(t, "a", stale[0].peer)
	require.Equal(t, clock.now().Add(-time.Minute), stale[0].at)

	require.NoError(t, s.forget(ctx, "a", "worker"))
	require.Equal(t, []string{placementKey("worker", "r"), reportKey("worker", "a")}, keys.take())
	cs, _ := advised(t, s, "worker", "r", 3)
	require.Equal(t, []string{"b"}, peersOf(cs))
	stale, err = s.staleSince(ctx, clock.now().Add(time.Second))
	require.NoError(t, err)
	require.Len(t, stale, 1, "a forgotten service is still heard from")
}

// A closed database is an error to every read and write, not an empty answer.
func TestAClosedStoreIsAnError(t *testing.T) {
	ctx := t.Context()
	s, _, clock := newStore(t)
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.5}))
	require.NoError(t, s.db.Close())
	var d protocolcache.Depends
	_, err := s.advise(ctx, "worker", "r", 3, &d)
	require.Error(t, err)
	_, _, err = s.roomOf(ctx, "a", "worker")
	require.Error(t, err)
	_, err = s.staleSince(ctx, clock.now())
	require.Error(t, err)
	require.Error(t, s.keep(ctx, report{peer: "a", service: "worker"}))
	require.Error(t, s.forget(ctx, "a", "worker"))

	fresh, _, _ := newStore(t)
	require.NoError(t, fresh.db.Close())
	_, err = fresh.ready(ctx)
	require.Error(t, err)
	require.Error(t, fresh.keep(ctx, report{peer: "a", service: "worker"}))
}
