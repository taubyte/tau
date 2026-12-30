package database

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/rendezvous"
	"github.com/taubyte/tau/services/database/model"
)

// pair is two real services that can reach each other, both holding the same
// database. The fleet is built before the services, since the sweep runs from Start.
type pair struct {
	at      address
	mn      *peer.Mocknet
	both    []*server
	nodes   map[string]*server
	holds   map[string]*says
	engines map[string]*accounting
	fleet   []rendezvous.Peer
	going   string // the peer placement does NOT want
	saying  *says
}

func pairOf(t *testing.T, floor int) *pair {
	t.Helper()

	mn := peertest.Net(t)
	reg := registered(t, mn)
	at := address{project: projectID, environment: "prod", id: kvID}

	out := &pair{at: at, mn: mn, nodes: map[string]*server{},
		holds: map[string]*says{}, engines: map[string]*accounting{}}
	var nodes []*server
	for range 2 {
		holds := &says{held: true, onDisk: []model.Spec{sessionsSpec()}}
		engine := &accounting{}
		registry := model.NewRegistry()
		require.NoError(t, registry.Register(t.Context(), engine))

		s := serveOn(t, mn, reg, floor,
			withEngines(registry),
			withHoldings(holds),
			withIdle(time.Hour),
			// LONG, so the only sweep in these tests is the one the test runs.
			// A ticking one would be a second actor racing the assertion.
			withSweep(time.Hour))
		out.nodes[s.peer], out.holds[s.peer], out.engines[s.peer] = s, holds, engine
		nodes = append(nodes, s)
	}
	// EACH FINDS THE OTHER, and whichever placement wants, the other is the one that
	// leaves. Asserting about a fixed one of the two would be asserting about a hash.
	finds(t, mn, nodes)
	out.both = nodes
	out.fleet = nodes[0].discovered()
	keeping := map[string]bool{}
	for _, id := range rendezvous.Desired(resourceOf(at), out.fleet, floor) {
		keeping[id] = true
	}
	for peer, holds := range out.holds {
		if !keeping[peer] {
			out.going, out.saying = peer, holds
		}
	}
	require.NotEmpty(t, out.going, "placement wanted both nodes; the floor is too high for this test")
	return out
}

// sweep runs the departing node's sweep until a run is carried intact: a release asks
// the node it leaves the database to, and a fault that loses the ask keeps the
// database where it is until the next sweep. No run releases a copy twice.
func (p *pair) sweep(t *testing.T) {
	t.Helper()
	for range attempts(t) {
		faults := faultsOf(p.mn, nodesOf(p.both...)...)
		seeing(t, p.both...)
		p.nodes[p.going].reconsider(t.Context())
		require.LessOrEqual(t, len(p.saying.destroyed), 1, "a copy was released twice")
		if faults.none() {
			return
		}
	}
}

// write puts the same row through one node's local surface.
func (p *pair) write(t *testing.T, peer, key, value string) {
	t.Helper()
	kv, err := localOf(t, p.nodes[peer]).OpenKV(t.Context(), sessionsGrant())
	require.NoError(t, err)
	require.NoError(t, kv.Put(t.Context(), key, []byte(value)))
}

func TestADatabaseIsReleasedOnlyToANodeThatHasIt(t *testing.T) {
	p := pairOf(t, 1)

	// BOTH HOLD THE SAME ROWS, which is what the digest compares.
	for peer := range p.nodes {
		p.write(t, peer, "session:1", "alice")
	}

	p.sweep(t)
	require.Len(t, p.saying.destroyed, 1, "the node that should not hold it kept it")
	require.Equal(t, kvID, p.saying.destroyed[0].Name)
}

func TestADatabaseIsNotReleasedToANodeThatIsBehind(t *testing.T) {
	p := pairOf(t, 1)

	// ONLY THE DEPARTING NODE HAS THE ROWS.
	p.write(t, p.going, "session:1", "alice")

	p.sweep(t)
	require.Empty(t, p.saying.destroyed,
		"the only copy was deleted because its replacement was merely alive")
}

func TestTheSweepRunsOnItsInterval(t *testing.T) {
	mn := peertest.Net(t)
	reg := registered(t, mn)

	holds := &says{held: true, onDisk: []model.Spec{sessionsSpec()}}
	registry := model.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), &accounting{}))

	serveOn(t, mn, reg, 1,
		withEngines(registry),
		withHoldings(holds),
		withIdle(time.Hour),
		withSweep(5*time.Millisecond))

	require.Eventually(t, func() bool { return holds.reads() > 0 },
		time.Second, 5*time.Millisecond, "the sweep never asked what this node holds")
}

// coHolders is two nodes that both hold a database and both should, and the one of
// them a test sweeps.
type coHolders struct {
	s     *server
	holds *says
	mn    *peer.Mocknet
	both  []*server
}

// repair runs s's sweep until a run is carried intact: a co-holder a fault kept from
// answering counts as short, and a declaration a fault kept from being read leaves
// the copy alone. No run deletes anything.
func (c coHolders) repair(t *testing.T) {
	t.Helper()
	for range attempts(t) {
		faults := faultsOf(c.mn, nodesOf(c.both...)...)
		seeing(t, c.both...)
		c.s.reconsider(t.Context())
		require.Empty(t, c.holds.destroyed, "repair deleted something")
		if faults.none() {
			return
		}
	}
}

// bothDesired is two nodes that BOTH hold a database and both should, which is
// the shape repair runs in: a holder checking its co-holder is still there.
func bothDesired(t *testing.T, otherHolds bool) coHolders {
	t.Helper()

	mn := peertest.Net(t)
	reg := registered(t, mn)

	var nodes []*server
	start := func(holds *says) *server {
		registry := model.NewRegistry()
		require.NoError(t, registry.Register(t.Context(), &accounting{}))

		// FLOOR TWO OVER TWO NODES, so both are desired and neither is leaving.
		s := serveOn(t, mn, reg, 2,
			withEngines(registry),
			withHoldings(holds),
			withIdle(time.Hour),
			withSweep(time.Hour))
		nodes = append(nodes, s)
		return s
	}

	mine := &says{held: true, onDisk: []model.Spec{sessionsSpec()}}
	start(&says{held: otherHolds})
	s := start(mine)
	finds(t, mn, nodes)
	return coHolders{s: s, holds: mine, mn: mn, both: nodes}
}

func TestACoHolderThatAnswersIsNotPending(t *testing.T) {
	c := bothDesired(t, true)

	c.repair(t)
	require.Zero(t, c.s.Pending())
}

func TestACoHolderThatDoesNotHoldItIsPending(t *testing.T) {
	c := bothDesired(t, false)

	c.repair(t)
	require.Equal(t, 1, c.s.Pending(),
		"a database whose second copy does not exist was counted as fine")
}

func TestAReleasedDatabaseIsNoLongerResident(t *testing.T) {
	p := pairOf(t, 1)

	for peer := range p.nodes {
		p.write(t, peer, "session:1", "alice")
	}

	p.sweep(t)
	require.Len(t, p.saying.destroyed, 1, "the node that should not hold it kept it")

	require.Zero(t, p.nodes[p.going].Held(),
		"the released database is still resident, so every later call is served from the store that was destroyed")
	require.Eventually(t, func() bool {
		_, live := p.engines[p.going].counts()
		return live == 0
	}, time.Second, 5*time.Millisecond, "the connection to the destroyed store was left open")
}

func TestAWriteDuringAReleaseIsNotDeletedByIt(t *testing.T) {
	p := pairOf(t, 1)

	for peer := range p.nodes {
		p.write(t, peer, "session:1", "alice")
	}

	// FROM INSIDE THE WINDOW: the row arrives while the replacement is
	// answering the digest ask, which is where every RTT of the release is.
	var (
		mu    sync.Mutex
		wrote error
		tried bool
	)
	for peer, holds := range p.holds {
		if peer == p.going {
			continue
		}
		holds.whenHeld(func() {
			mu.Lock()
			defer mu.Unlock()
			if tried {
				return
			}
			tried = true

			kv, err := localOf(t, p.nodes[p.going]).OpenKV(context.Background(), sessionsGrant())
			if err != nil {
				wrote = err
				return
			}
			wrote = kv.Put(context.Background(), "session:2", []byte("bob"))
		})
	}

	p.sweep(t)

	mu.Lock()
	defer mu.Unlock()
	require.True(t, tried, "nothing was written during the release, so this proves nothing")
	require.NoError(t, wrote, "a write was refused before anything had been decided")
	require.Empty(t, p.saying.destroyed,
		"a write accepted during the release was deleted with the database")
}
