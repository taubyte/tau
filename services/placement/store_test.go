package placement

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/pkg/rendezvous"
	"github.com/taubyte/tau/services/placement/client"
)

// quiet is a policy whose load no test reaches.
var quiet = policy{candidates: 3, load: 1 << 30}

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

// newStore is a store with the kernel on.
func newStore(t *testing.T) (*checked, *told, *testClock) {
	t.Helper()
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	var keys told
	db, err := raftsql.Open(t.Context(), raftsql.Config{Root: t.TempDir(), Name: client.Descriptor.Name, Protocol: client.Protocol, Groups: raft.MockGroups{}, Node: p, Changes: &keys})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	clock := &testClock{at: time.Unix(1_800_000_000, 0)}
	return &checked{store: &store{db: db, now: clock.now}, k: &kernel{t: t}, clock: clock}, &keys, clock
}

func advised(t *testing.T, s *checked, service, resource string, n int) ([]candidate, protocolcache.Depends) {
	t.Helper()
	return advisedUnder(t, s, quiet, service, resource, n)
}

// advisedUnder is advised under pol, whose load a workload's pair is ordered by.
func advisedUnder(t *testing.T, s *checked, pol policy, service, resource string, n int) ([]candidate, protocolcache.Depends) {
	t.Helper()
	var d protocolcache.Depends
	cs, err := s.advise(t.Context(), service, resource, n, pol, &d)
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
	_, ok, err := s.sightOf(t.Context(), "a", "worker")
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
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.5, placements: []placed{{resource: "r1"}, {resource: "r2"}}}, quiet))
	require.Equal(t, []string{placementKey("worker", "r1"), placementKey("worker", "r2"), reportKey("worker", "a")}, keys.take())

	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.52, placements: []placed{{resource: "r1"}, {resource: "r2"}}}, quiet))
	require.Empty(t, keys.take(), "a room that moved less than a step, and the same placements, told readers")

	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.9, placements: []placed{{resource: "r2"}, {resource: "r3"}}}, quiet))
	require.Equal(t, []string{placementKey("worker", "r1"), placementKey("worker", "r3"), reportKey("worker", "a")}, keys.take())
	seen, ok, err := s.sightOf(ctx, "a", "worker")
	require.NoError(t, err)
	require.True(t, ok)
	require.InDelta(t, 0.9, seen.room, 1e-9)

	cs, _ := advised(t, s, "worker", "r1", 3)
	require.Equal(t, []candidate{{peer: "a", room: 0.9}}, cs, "a placement no longer reported is still held")
}

// A grant stands for as long as a report may be late, since a report read before the
// node was granted, or before it started what it was granted, is no word on it; past
// that, a report that does not name it drops it. Meanwhile it counts against the
// ceiling.
func TestAGrantStandsForAsLongAsAReportMayBeLate(t *testing.T) {
	ctx := t.Context()
	s, _, clock := newStore(t)
	pol := quiet
	pol.stale = time.Minute
	ok, err := s.grant(ctx, "a", "worker", "svc", 1)
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.5}, pol))
	clock.advance(30 * time.Second)
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.5}, pol))
	cs, _ := advised(t, s, "worker", "svc", 3)
	require.Equal(t, []string{"a"}, holdersOf(cs), "a report within the grant's time dropped it")
	ok, err = s.grant(ctx, "b", "worker", "svc", 1)
	require.NoError(t, err)
	require.False(t, ok, "a second node passed the ceiling while the first grant stood")

	clock.advance(time.Minute)
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.5}, pol))
	cs, _ = advised(t, s, "worker", "svc", 3)
	require.Empty(t, holdersOf(cs), "a report past the grant's time that does not name it kept it")

	ok, err = s.grant(ctx, "b", "worker", "svc", 1)
	require.NoError(t, err)
	require.True(t, ok)
	clock.advance(2 * time.Minute)
	require.NoError(t, s.keep(ctx, report{peer: "b", service: "worker", room: 0.5, placements: []placed{{resource: "svc"}}}, pol))
	cs, _ = advised(t, s, "worker", "svc", 3)
	require.Equal(t, []string{"b"}, holdersOf(cs), "a grant its node reports is kept")

	require.NoError(t, s.forget(ctx, "b", "worker"))
	ok, err = s.grant(ctx, "c", "worker", "svc", 1)
	require.NoError(t, err)
	require.True(t, ok, "a forgotten node's grant still counted")
}

func holdersOf(cs []candidate) []string {
	var out []string
	for _, c := range cs {
		if c.holds {
			out = append(out, c.peer)
		}
	}
	return out
}

// Advice names those holding the resource first, by room, then the others by room,
// at most n.
func TestAdviceNamesHoldersFirstThenRoom(t *testing.T) {
	ctx := t.Context()
	s, _, _ := newStore(t)
	for _, r := range []report{
		{peer: "a", service: "worker", room: 0.2, placements: []placed{{resource: "r"}}},
		{peer: "b", service: "worker", room: 0.7, placements: []placed{{resource: "r"}}},
		{peer: "c", service: "worker", room: 0.9},
		{peer: "d", service: "worker", room: 0.4},
		{peer: "e", service: "gateway", room: 1, placements: []placed{{resource: "r"}}},
	} {
		require.NoError(t, s.keep(ctx, r, quiet))
	}
	cs, _ := advised(t, s, "worker", "r", 3)
	require.Equal(t, []candidate{{peer: "b", holds: true, room: 0.7, placed: placed{resource: "r"}}, {peer: "a", holds: true, room: 0.2, placed: placed{resource: "r"}}, {peer: "c", room: 0.9}}, cs)
	cs, _ = advised(t, s, "worker", "r", 1)
	require.Equal(t, []string{"b", "a", "c"}, peersOf(cs), "every holder, and one to grow onto, whatever n")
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
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.5, placements: []placed{{resource: "r"}}}, quiet))
	require.NoError(t, s.keep(ctx, report{peer: "b", service: "worker", room: 0.5}, quiet))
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

// Hearing from one service of a node marks that one alone: another it runs is as
// silent as it was.
func TestHearingFromOneServiceLeavesTheNodesOthers(t *testing.T) {
	ctx := t.Context()
	s, _, clock := newStore(t)
	require.NoError(t, s.keep(ctx, report{peer: "b", service: "worker", room: 0.5}, quiet))
	require.NoError(t, s.keep(ctx, report{peer: "b", service: "gateway", room: 0.5}, quiet))
	clock.advance(time.Minute)
	require.NoError(t, s.seen(ctx, "b", "worker"))
	stale, err := s.staleSince(ctx, clock.now())
	require.NoError(t, err)
	require.Equal(t, []heard{{peer: "b", service: "gateway", at: clock.now().Add(-time.Minute)}}, stale)
}

// A closed database is an error to every read and write, not an empty answer.
func TestAClosedStoreIsAnError(t *testing.T) {
	ctx := t.Context()
	s, _, clock := newStore(t)
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.5}, quiet))
	require.NoError(t, s.db.Close())
	var d protocolcache.Depends
	_, err := s.advise(ctx, "worker", "r", 3, quiet, &d)
	require.Error(t, err)
	_, _, err = s.sightOf(ctx, "a", "worker")
	require.Error(t, err)
	_, err = s.staleSince(ctx, clock.now())
	require.Error(t, err)
	require.Error(t, s.keep(ctx, report{peer: "a", service: "worker"}, quiet))
	require.Error(t, s.forget(ctx, "a", "worker"))

	fresh, _, _ := newStore(t)
	require.NoError(t, fresh.db.Close())
	_, err = fresh.ready(ctx)
	require.Error(t, err)
	require.Error(t, fresh.keep(ctx, report{peer: "a", service: "worker"}, quiet))
}

// What a service is handling moves at every report and tells no reader; where
// clients reach it does.
func TestHandlingIsKeptQuietlyAndAddressesAreTold(t *testing.T) {
	ctx := t.Context()
	s, keys, _ := newStore(t)
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "gateway", room: 1, handling: 3, addresses: []string{"203.0.113.9"}}, quiet))
	keys.take()
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "gateway", room: 1, handling: 40, addresses: []string{"203.0.113.9"}}, quiet))
	require.Empty(t, keys.take(), "what a gateway is handling told readers")
	seen, ok, err := s.sightOf(ctx, "a", "gateway")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, sight{room: 1, handling: 40, addresses: []string{"203.0.113.9"}}, seen)

	require.NoError(t, s.keep(ctx, report{peer: "a", service: "gateway", room: 1, handling: 40, addresses: []string{"198.51.100.4", "2001:db8::1"}}, quiet))
	require.Equal(t, []string{reportKey("gateway", "a")}, keys.take(), "a node that moved was not told")
	cs, _ := advised(t, s, "gateway", "shop.example.com", 3)
	require.Equal(t, []candidate{{peer: "a", room: 1, handling: 40, addresses: []string{"198.51.100.4", "2001:db8::1"}}}, cs)
}

// A proxy holds a socket per protocol on one name, each a candidate saying where a
// client connects; a socket that moves port is told.
func TestAProxysSocketsAreWhereClientsConnect(t *testing.T) {
	ctx := t.Context()
	s, keys, _ := newStore(t)
	sockets := []placed{
		{resource: "db.shop.example.com", protocol: "postgres", transport: "tcp", port: 40001},
		{resource: "db.shop.example.com", protocol: "https", transport: "tcp", port: 40002},
	}
	require.NoError(t, s.keep(ctx, report{peer: "p", service: "proxy", room: 0.9, addresses: []string{"203.0.113.7"}, placements: sockets}, quiet))
	keys.take()
	cs, _ := advised(t, s, "proxy", "db.shop.example.com", 3)
	require.Equal(t, []candidate{
		{peer: "p", holds: true, room: 0.9, addresses: []string{"203.0.113.7"}, placed: placed{resource: "db.shop.example.com", protocol: "https", transport: "tcp", port: 40002}},
		{peer: "p", holds: true, room: 0.9, addresses: []string{"203.0.113.7"}, placed: placed{resource: "db.shop.example.com", protocol: "postgres", transport: "tcp", port: 40001}},
	}, cs)

	sockets[0].port = 40003
	require.NoError(t, s.keep(ctx, report{peer: "p", service: "proxy", room: 0.9, addresses: []string{"203.0.113.7"}, placements: sockets}, quiet))
	require.Equal(t, []string{placementKey("proxy", "db.shop.example.com")}, keys.take(), "a socket that moved was not told")
	cs, _ = advised(t, s, "proxy", "db.shop.example.com", 3)
	require.Equal(t, 40003, cs[1].port)
}

// How many nodes should hold a resource follows the load on those holding it: one
// when none does, one more when every one is busy, one fewer when every one is idle.
func TestCarriersFollowTheLoad(t *testing.T) {
	pol := policy{load: 100}
	free := []candidate{{peer: "a"}, {peer: "b"}}
	require.Equal(t, 1, carriersOf(t, pol, free, unbounded), "a resource nobody holds goes to one node")
	require.Equal(t, 0, carriersOf(t, pol, nil, unbounded))
	busy := []candidate{{peer: "a", holds: true, handling: 100}, {peer: "b"}}
	require.Equal(t, 2, carriersOf(t, pol, busy, unbounded), "every holder past the load, and nobody added")
	steady := []candidate{{peer: "a", holds: true, handling: 50}, {peer: "b"}}
	require.Equal(t, 1, carriersOf(t, pol, steady, unbounded))
	idle := []candidate{{peer: "a", holds: true, handling: 1}, {peer: "b", holds: true, handling: 2}}
	require.Equal(t, 1, carriersOf(t, pol, idle, unbounded), "two idle holders kept both")
	alone := []candidate{{peer: "a", holds: true, handling: 500}}
	require.Equal(t, 1, carriersOf(t, pol, alone, unbounded), "more holders than nodes")
	require.Equal(t, 2, policy{}.band(0), "a policy with no load counts everything as busy")
	require.Equal(t, 2, carriersOf(t, policy{}, busy, unbounded))

	// A service's scale bounds it: its floor however idle, its ceiling however busy.
	three := []candidate{{peer: "a"}, {peer: "b"}, {peer: "c"}}
	require.Equal(t, 2, carriersOf(t, pol, three, bounds{least: 2, most: 4}), "a floor of two nobody holds yet")
	require.Equal(t, 1, carriersOf(t, pol, busy, bounds{least: 1, most: 1}), "a busy service at its ceiling grew")
	require.Equal(t, 2, carriersOf(t, pol, idle, bounds{least: 2, most: 2}), "an idle service shrank under its floor")
}

// carriersOf is the policy's carriers of cs within b, rechecked by the kernel.
func carriersOf(t *testing.T, pol policy, cs []candidate, b bounds) int {
	t.Helper()
	n := pol.carriers(cs, b)
	(&kernel{t: t}).carriers(sightsOf(cs), scale{least: b.least, most: b.most}, pol.load, n)
	return n
}

// A report whose handling moves into another band tells readers, so how many nodes
// hold a resource is read again.
func TestALoadThatChangesBandIsTold(t *testing.T) {
	ctx := t.Context()
	s, keys, _ := newStore(t)
	pol := policy{load: 100}
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "proxy", room: 1, handling: 10}, pol))
	keys.take()
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "proxy", room: 1, handling: 20}, pol))
	require.Empty(t, keys.take(), "a load that stayed idle told readers")
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "proxy", room: 1, handling: 150}, pol))
	require.Equal(t, []string{reportKey("proxy", "a")}, keys.take(), "a proxy that got busy was not told")
}

// Nodes asking at once for a resource with a ceiling are granted it no more times
// than the ceiling, since the count and the grant are one commit.
func TestGrantsAskedAtOnceStayWithinTheCeiling(t *testing.T) {
	ctx := t.Context()
	s, _, _ := newStore(t)
	granted := make([]bool, 8)
	errs := make([]error, len(granted))
	var wg sync.WaitGroup
	for i := range granted {
		wg.Go(func() {
			granted[i], errs[i] = s.store.grant(ctx, fmt.Sprintf("node%d", i), "worker", "svc", 2)
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))
	st, err := read(ctx, s.db)
	require.NoError(t, err)
	s.k.within(st, "worker", "svc", 2)
	var holders []string
	for _, p := range st.placements {
		holders = append(holders, p.peer)
	}
	var yes []string
	for i, ok := range granted {
		if ok {
			yes = append(yes, fmt.Sprintf("node%d", i))
		}
	}
	require.Equal(t, holders, yes, "the nodes granted it are not the nodes holding it")
	require.Len(t, yes, 2)
}

// A proxy holding a socket per protocol on one name is one node of those advised:
// another is still named beside it, to grow onto once it is busy.
func TestANodeHoldingManySocketsLeavesANodeToGrowOnto(t *testing.T) {
	ctx := t.Context()
	s, _, _ := newStore(t)
	sockets := []placed{
		{resource: "db.shop.example.com", protocol: "https", transport: "tcp", port: 40001},
		{resource: "db.shop.example.com", protocol: "mysql", transport: "tcp", port: 40002},
		{resource: "db.shop.example.com", protocol: "postgres", transport: "tcp", port: 40003},
	}
	require.NoError(t, s.keep(ctx, report{peer: "p", service: "proxy", room: 0.9, handling: 50, placements: sockets}, quiet))
	require.NoError(t, s.keep(ctx, report{peer: "q", service: "proxy", room: 0.5}, quiet))
	cs, _ := advised(t, s, "proxy", "db.shop.example.com", 3)
	require.Equal(t, []string{"p", "p", "p", "q"}, peersOf(cs))
	require.Equal(t, 2, carriersOf(t, policy{load: 10}, cs, unbounded), "a busy proxy holding many sockets grew onto nobody")
}

// ranking is the nodes rendezvous ranks for resource, highest first.
func ranking(resource string, nodes ...string) []string {
	peers := make([]rendezvous.Peer, len(nodes))
	for i, n := range nodes {
		peers[i] = rendezvous.Peer{ID: n, Accepts: true}
	}
	return rendezvous.Desired(resource, peers, len(nodes))
}

// A WORKLOAD STAYS HOT ON A COUPLE OF NODES. Of those holding it, the two rendezvous
// ranks highest for its handle come first, the less busy of them first and the
// higher ranked on a tie, then the other holders by room, then a node to grow onto.
func TestAWorkloadsPairComesFirstTheLessBusyOfItFirst(t *testing.T) {
	ctx := t.Context()
	s, _, _ := newStore(t)
	pol := policy{candidates: 3, load: 100}
	const fn = "shop/prod/checkout"
	ranked := ranking(fn, "a", "b", "c", "d")
	reported := func(peer string, handling uint64) {
		t.Helper()
		// The pair has the least room, so room alone would put it last.
		room := 0.2 + 0.2*float64(slices.Index(ranked, peer))
		require.NoError(t, s.keep(ctx, report{peer: peer, service: "worker", room: room, handling: handling,
			placements: []placed{{resource: fn}, {resource: "shop/prod"}}}, pol))
	}
	for _, peer := range ranked {
		reported(peer, 0)
	}
	require.NoError(t, s.keep(ctx, report{peer: "e", service: "worker", room: 1}, pol))

	cs, _ := advisedUnder(t, s, pol, "worker", fn, 3)
	require.Equal(t, []string{ranked[0], ranked[1], ranked[3], ranked[2]}, holdersOf(cs), "both idle, the higher ranked first")
	require.Equal(t, []string{ranked[0], ranked[1], ranked[3], ranked[2], "e"}, peersOf(cs))

	reported(ranked[0], 20)
	cs, _ = advisedUnder(t, s, pol, "worker", fn, 3)
	require.Equal(t, []string{ranked[0], ranked[1], ranked[3], ranked[2]}, holdersOf(cs), "a load in the same band is a tie")

	reported(ranked[0], 30)
	cs, _ = advisedUnder(t, s, pol, "worker", fn, 3)
	require.Equal(t, []string{ranked[1], ranked[0], ranked[3], ranked[2]}, holdersOf(cs), "the busier of the pair went first")

	reported(ranked[1], 100)
	cs, _ = advisedUnder(t, s, pol, "worker", fn, 3)
	require.Equal(t, []string{ranked[0], ranked[1], ranked[3], ranked[2]}, holdersOf(cs), "the busier of the pair went first")

	cs, _ = advisedUnder(t, s, pol, "worker", "shop/prod", 3)
	require.Equal(t, []string{ranked[3], ranked[2], ranked[1], ranked[0]}, holdersOf(cs), "a deployment is no workload, and its holders go by room")
}

// A workload one node holds has that node first, however busy, and one nobody holds
// is any node by room.
func TestAWorkloadHeldByOneNodeOrNoneHasNoPair(t *testing.T) {
	ctx := t.Context()
	s, _, _ := newStore(t)
	pol := policy{candidates: 3, load: 100}
	const fn = "shop/prod/checkout"
	require.NoError(t, s.keep(ctx, report{peer: "a", service: "worker", room: 0.2, handling: 500, placements: []placed{{resource: fn}}}, pol))
	require.NoError(t, s.keep(ctx, report{peer: "b", service: "worker", room: 0.9}, pol))
	require.NoError(t, s.keep(ctx, report{peer: "c", service: "worker", room: 0.5}, pol))

	cs, _ := advisedUnder(t, s, pol, "worker", fn, 3)
	require.Equal(t, []string{"a"}, holdersOf(cs))
	require.Equal(t, []string{"a", "b", "c"}, peersOf(cs))

	cs, _ = advisedUnder(t, s, pol, "worker", "shop/prod/nobody", 3)
	require.Empty(t, holdersOf(cs))
	require.Equal(t, []string{"b", "c", "a"}, peersOf(cs))
}

// Every placement node orders a workload's holders the same from the same state,
// whatever order the reports came in.
func TestAWorkloadsPairIsTheSameOnEveryNode(t *testing.T) {
	ctx := t.Context()
	pol := policy{candidates: 3, load: 100}
	const fn = "shop/prod/checkout"
	reports := []report{
		{peer: "a", service: "worker", room: 0.5, handling: 10, placements: []placed{{resource: fn}}},
		{peer: "b", service: "worker", room: 0.5, handling: 60, placements: []placed{{resource: fn}}},
		{peer: "c", service: "worker", room: 0.5, handling: 30, placements: []placed{{resource: fn}}},
		{peer: "d", service: "worker", room: 0.5, placements: []placed{{resource: fn}}},
		{peer: "e", service: "worker", room: 0.5, handling: 99, placements: []placed{{resource: fn}}},
	}
	var answers [][]string
	for _, order := range [][]int{{0, 1, 2, 3, 4}, {4, 3, 2, 1, 0}, {2, 0, 4, 1, 3}} {
		s, _, _ := newStore(t)
		for _, i := range order {
			require.NoError(t, s.keep(ctx, reports[i], pol))
		}
		cs, _ := advisedUnder(t, s, pol, "worker", fn, 3)
		answers = append(answers, peersOf(cs))
	}
	require.Equal(t, answers[0], answers[1])
	require.Equal(t, answers[0], answers[2])
}
