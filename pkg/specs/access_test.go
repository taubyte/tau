package specs_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
)

// Every test reads the vocabulary's own fixture, compiled.

func basic(t *testing.T) *specs.Project {
	t.Helper()
	return loadFixture(t, basicFixture, "prod", "main")
}

// invoice is the fixture's own worked example: it reads a cache and writes the
// books, from inside a namespace.
func invoice(t *testing.T) (specs.Resource, []string) {
	t.Helper()

	r, _, err := basic(t).Resource([]string{"billing"}, "function", "invoice")
	require.NoError(t, err)
	return r, []string{"billing"}
}

func TestAResourceReadsItsOwnAccessBlock(t *testing.T) {
	r, _ := invoice(t)

	caches := r.Reaches("cache")
	require.Len(t, caches, 1)
	require.Equal(t, "sessions", caches[0].Label)
	require.Equal(t, []string{"get"}, caches[0].Ops)
	require.Equal(t, "cache", caches[0].Kind)

	// Sorted by label, asserted over many reads because the map underneath is
	// unordered.
	for range 20 {
		databases := r.Reaches("database")
		require.Len(t, databases, 2)
		require.Equal(t, "ledger", databases[0].Label)
		require.Equal(t, "profiles", databases[1].Label, "sorted by label")
	}
}

func TestAKindNothingWasDeclaredForIsEmpty(t *testing.T) {
	r, _ := invoice(t)
	require.Empty(t, r.Reaches("storage"))
	require.Empty(t, r.Reaches("queue"))
}

func TestALoweredResourceIsNotMistakenForAGrant(t *testing.T) {
	// The agent's `database:` map holds two access entries AND its own lowered
	// memory database, which is the one keyed by an id.
	r, _, err := basic(t).Resource(nil, "agent", "support")
	require.NoError(t, err)

	// The lowered child is in the compiled message, held apart from the grants...
	agent, ok := r.Message().(*pb.Agent)
	require.True(t, ok)
	require.NotEmpty(t, agent.GetDatabaseHeld(), "the agent holds its own database")
	require.Len(t, agent.GetDatabase(), 2, "beside its two grants")

	// ...and is not a grant.
	for _, reach := range r.Reaches("database") {
		require.NotEmpty(t, reach.Ops, "an entry with no ops is not a grant")
		require.Error(t, uuid.Validate(reach.Label), "an id is not a label: %s", reach.Label)
	}
}

// A resource is stateful only when one of its access entries attaches state to it,
// as mounting a volume does: reaching a cache, a secret or a database does not, and
// nothing the author writes says otherwise.
func TestAResourceIsStatefulOnlyWhenSomethingKeepsStateForIt(t *testing.T) {
	p := basic(t)
	for name, mounts := range map[string]bool{"db": true, "api": false} {
		r, _, err := p.Resource(nil, "service", name)
		require.NoError(t, err)
		require.Equal(t, mounts, r.Stateful(), name)
	}
	r, _ := invoice(t)
	require.False(t, r.Stateful(), "a function reaching a cache and databases is stateful")

	for project, mounts := range map[string]bool{"with/volume": true, "with/stateless": false} {
		r, _, err := loadFixture(t, "../../instance/dream/projects/"+project, "prod", "main").Resource(nil, "service", "whoami")
		require.NoError(t, err)
		require.Equal(t, mounts, r.Stateful(), project)
	}
}

func TestOneLabelResolvesToADifferentCachePerNamespace(t *testing.T) {
	p := basic(t)
	r, asker := invoice(t)

	reach := r.Reaches("cache")[0]
	require.Equal(t, "sessions", reach.Label)

	target, mine, err := p.Reached(asker, reach)
	require.NoError(t, err)
	require.Equal(t, "sessions", specs.ReadCache(target).Name)
	require.Contains(t, specs.ReadCache(target).Description, "billing's sessions")

	// The same entry, asked from another namespace, is another cache.
	_, theirs, err := p.Reached([]string{"shop"}, reach)
	require.NoError(t, err)
	require.NotEqual(t, mine, theirs, "two namespaces, one label, two caches")

	_, deeper, err := p.Reached([]string{"shop", "local"}, reach)
	require.NoError(t, err)
	require.NotEqual(t, theirs, deeper, "and the nested one is its own again")
}

func TestAnAbsolutePathIsFromTheRoot(t *testing.T) {
	p := basic(t)

	// A resource sitting in /shop reaching /billing must find billing's, not
	// /shop/billing's.
	notify, _, err := p.Resource([]string{"shop"}, "function", "notify")
	require.NoError(t, err)

	absolute := 0
	for _, reach := range notify.Reaches("cache") {
		if !strings.HasPrefix(reach.Name, "/") {
			continue
		}
		absolute++

		_, id, err := p.Reached([]string{"shop"}, reach)
		require.NoError(t, err, reach.Label)

		// The same entry read from a DIFFERENT asker resolves to the same
		// resource, which is what "absolute" means.
		_, other, err := p.Reached(nil, reach)
		require.NoError(t, err)
		require.Equal(t, id, other)
	}
	require.NotZero(t, absolute, "the fixture's notify reaches the orders cache by an absolute path")
}

func TestABareNameIsTheAskersOwn(t *testing.T) {
	p := basic(t)
	reach := specs.Reach{Kind: "cache", Label: "orders", Ops: []string{"get"}}

	// orders is at the root: not found from billing unless the path says where.
	_, _, err := p.Reached([]string{"billing"}, reach)
	require.ErrorIs(t, err, specs.ErrNotFound)

	reach.Name = "/orders"
	_, id, err := p.Reached([]string{"billing"}, reach)
	require.NoError(t, err)
	require.NotEmpty(t, id)
}

func TestAReachThatResolvesToNothingSaysWhichLabel(t *testing.T) {
	p := basic(t)

	_, _, err := p.Reached(nil, specs.Reach{
		Kind: "cache", Label: "nope", Ops: []string{"get"},
	})
	require.ErrorIs(t, err, specs.ErrNotFound)
	require.ErrorContains(t, err, `cache "nope"`)
}

func TestAnExplicitNameIsWhatIsLookedUp(t *testing.T) {
	p := basic(t)

	_, id, err := p.Reached(nil, specs.Reach{
		Kind: "cache", Label: "whatever-i-call-it", Name: "orders", Ops: []string{"get"},
	})
	require.NoError(t, err)
	require.NotEmpty(t, id)
}

func TestAToolBoundTravelsWithTheGrant(t *testing.T) {
	r, _, err := basic(t).Resource(nil, "agent", "support")
	require.NoError(t, err)

	mcps := r.Reaches("mcp")
	require.Len(t, mcps, 1)
	require.Equal(t, []string{"checkout"}, mcps[0].Tools)

	// and an entry that names none is on every tool, which is the other half
	r, _ = invoice(t)
	for _, reach := range r.Reaches("database") {
		require.Empty(t, reach.Tools)
	}
}
