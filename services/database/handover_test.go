package database

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/database"
	"github.com/taubyte/tau/pkg/rendezvous"
)

// pair is two real services that can reach each other, both holding the same
// database. The fleet is built before the services, since the sweep runs from Start.
type pair struct {
	at      address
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

	out := &pair{at: at, nodes: map[string]*server{},
		holds: map[string]*says{}, engines: map[string]*accounting{}}
	var nodes []*server
	var nets []*network
	for range 2 {
		holds := &says{held: true, onDisk: []database.Spec{sessionsSpec()}}
		engine := &accounting{}
		registry := database.NewRegistry()
		require.NoError(t, registry.Register(t.Context(), engine))

		s, net := serveOn(t, mn, reg, floor,
			withEngines(registry),
			withHoldings(holds),
			withIdle(time.Hour),
			// LONG, so the only sweep in these tests is the one the test runs.
			// A ticking one would be a second actor racing the assertion.
			withSweep(time.Hour))
		out.nodes[s.peer], out.holds[s.peer], out.engines[s.peer] = s, holds, engine
		nodes, nets = append(nodes, s), append(nets, net)
	}
	require.NoError(t, mn.LinkAll())
	// EACH FINDS THE OTHER, and whichever placement wants, the other is the one that
	// leaves. Asserting about a fixed one of the two would be asserting about a hash.
	finds(nodes, nets)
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

// write puts the same row through one node's local surface.
func (p *pair) write(t *testing.T, peer, key, value string) {
	t.Helper()
	kv, err := p.nodes[peer].Local().OpenKV(t.Context(), sessionsGrant())
	require.NoError(t, err)
	require.NoError(t, kv.Put(t.Context(), key, []byte(value)))
}

func TestADatabaseIsReleasedOnlyToANodeThatHasIt(t *testing.T) {
	p := pairOf(t, 1)

	// BOTH HOLD THE SAME ROWS, which is what the digest compares.
	for peer := range p.nodes {
		p.write(t, peer, "session:1", "alice")
	}

	p.nodes[p.going].reconsider(t.Context())
	require.Len(t, p.saying.destroyed, 1, "the node that should not hold it kept it")
	require.Equal(t, kvID, p.saying.destroyed[0].Name)
}

func TestADatabaseIsNotReleasedToANodeThatIsBehind(t *testing.T) {
	p := pairOf(t, 1)

	// ONLY THE DEPARTING NODE HAS THE ROWS.
	p.write(t, p.going, "session:1", "alice")

	p.nodes[p.going].reconsider(t.Context())
	require.Empty(t, p.saying.destroyed,
		"the only copy was deleted because its replacement was merely alive")
}

func TestTheSweepRunsOnItsInterval(t *testing.T) {
	mn := peertest.Net(t)
	reg := registered(t, mn)

	holds := &says{held: true, onDisk: []database.Spec{sessionsSpec()}}
	registry := database.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), &accounting{}))

	serveOn(t, mn, reg, 1,
		withEngines(registry),
		withHoldings(holds),
		withIdle(time.Hour),
		withSweep(5*time.Millisecond))

	require.Eventually(t, func() bool { return holds.reads() > 0 },
		time.Second, 5*time.Millisecond, "the sweep never asked what this node holds")
}

// bothDesired is two nodes that BOTH hold a database and both should, which is
// the shape repair runs in: a holder checking its co-holder is still there.
func bothDesired(t *testing.T, otherHolds bool) (*server, *says) {
	t.Helper()

	mn := peertest.Net(t)
	reg := registered(t, mn)

	var nodes []*server
	var nets []*network
	start := func(holds *says) *server {
		registry := database.NewRegistry()
		require.NoError(t, registry.Register(t.Context(), &accounting{}))

		// FLOOR TWO OVER TWO NODES, so both are desired and neither is leaving.
		s, net := serveOn(t, mn, reg, 2,
			withEngines(registry),
			withHoldings(holds),
			withIdle(time.Hour),
			withSweep(time.Hour))
		nodes, nets = append(nodes, s), append(nets, net)
		return s
	}

	mine := &says{held: true, onDisk: []database.Spec{sessionsSpec()}}
	start(&says{held: otherHolds})
	s := start(mine)
	require.NoError(t, mn.LinkAll())
	finds(nodes, nets)
	return s, mine
}

func TestACoHolderThatAnswersIsNotPending(t *testing.T) {
	s, holds := bothDesired(t, true)

	s.reconsider(t.Context())
	require.Zero(t, s.Pending())
	require.Empty(t, holds.destroyed, "repair deleted something")
}

func TestACoHolderThatDoesNotHoldItIsPending(t *testing.T) {
	s, holds := bothDesired(t, false)

	s.reconsider(t.Context())
	require.Equal(t, 1, s.Pending(),
		"a database whose second copy does not exist was counted as fine")
	require.Empty(t, holds.destroyed, "repair is not allowed to delete anything")
}

func TestAReleasedDatabaseIsNoLongerResident(t *testing.T) {
	p := pairOf(t, 1)

	for peer := range p.nodes {
		p.write(t, peer, "session:1", "alice")
	}

	p.nodes[p.going].reconsider(t.Context())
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

			kv, err := p.nodes[p.going].Local().OpenKV(context.Background(), sessionsGrant())
			if err != nil {
				wrote = err
				return
			}
			wrote = kv.Put(context.Background(), "session:2", []byte("bob"))
		})
	}

	p.nodes[p.going].reconsider(t.Context())

	mu.Lock()
	defer mu.Unlock()
	require.True(t, tried, "nothing was written during the release, so this proves nothing")
	require.NoError(t, wrote, "a write was refused before anything had been decided")
	require.Empty(t, p.saying.destroyed,
		"a write accepted during the release was deleted with the database")
}
