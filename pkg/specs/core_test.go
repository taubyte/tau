package specs_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
)

// core_test covers the addressing the generated readers sit on: turning a name
// into a resource, an id back into an address, and a written path into the scope
// a lookup takes.

// A PATH IS RESOLVED IN ONE DIRECTION. An absolute one ignores the asker entirely
// — the leading "/" is in the grammar for exactly that — and a relative one hangs
// off whoever asked.
func TestAPathResolvesFromWhoAsked(t *testing.T) {
	type testCase struct {
		asker []string
		path  string
		scope []string
		name  string
	}
	for _, c := range []testCase{
		{[]string{"shop"}, "orders", []string{"shop"}, "orders"},
		{[]string{"shop"}, "local/relay", []string{"shop", "local"}, "relay"},
		{[]string{"shop"}, "/billing/ledger", []string{"billing"}, "ledger"},
		{[]string{"shop"}, "/orders", nil, "orders"},
		{nil, "orders", nil, "orders"},
	} {
		scope, name := specs.RefPath(c.asker, c.path)
		require.Equal(t, c.scope, scope, "%v %q", c.asker, c.path)
		require.Equal(t, c.name, name, "%v %q", c.asker, c.path)
	}
	require.Equal(t, "/shop/local/relay", specs.PathOf([]string{"shop", "local"}, "relay"))
	require.Equal(t, "/orders", specs.PathOf(nil, "orders"), "the root is a chain of nothing")
}

// TestANIDGOESBACKTOANADDRESS. A reference resolves to an id and a reachable
// name arrives as one, so both need the other direction.
func TestAnIdLocatesBackToItsAddress(t *testing.T) {
	p := load(t)

	_, id, err := p.Resource([]string{"shop"}, "function", "notify")
	require.NoError(t, err)

	kind, scope, name, ok := p.Locate(id)
	require.True(t, ok)
	require.Equal(t, "function", kind)
	require.Equal(t, []string{"shop"}, scope)
	require.Equal(t, "notify", name)

	_, _, _, ok = p.Locate("QmNothingWasEverFiledUnderThis")
	require.False(t, ok, "an id nobody filed is not an address")
}

// Every resource of a kind is listed by its id, each locating back to that kind.
func TestEveryResourceOfAKindIsListedByItsID(t *testing.T) {
	p := load(t)
	ids := p.IDs("function")
	require.Len(t, ids, len(p.Declared("function")))
	require.IsIncreasing(t, ids)
	for _, id := range ids {
		kind, _, _, ok := p.Locate(id)
		require.True(t, ok)
		require.Equal(t, "function", kind)
	}
	require.Empty(t, p.IDs("nothing"))
}

// TestAHANDLEISTHEDEPLOYMENTANDTHERESOURCE, which is what a tier opens a
// backing by — two deployments of one resource are two backings.
func TestAHandleCarriesTheDeployment(t *testing.T) {
	require.Equal(t, "shop/prod/QmThing", specs.Handle("shop", "prod", "QmThing"))
	require.NotEqual(t, specs.Handle("shop", "prod", "QmThing"), specs.Handle("shop", "preview", "QmThing"),
		"one resource in two environments is two handles")
}

// TestABLOCKISREADWHERETHEREISONE, and a bare path where the value is a scalar —
// which is the difference between a block and a bare path in this vocabulary.
func TestABlockAndABarePathAreTold(t *testing.T) {
	p := load(t)

	fn, _, err := p.Resource(nil, "package", "reserve-stock-code")
	require.NoError(t, err)

	pkg := specs.ReadPackage(fn)
	require.True(t, pkg.Build.Declared)
	require.Equal(t, "steps", pkg.Build.Kind)

	require.NotEmpty(t, pkg.Source.Value, "the fixture writes the bare form, which is a string")
	require.Empty(t, pkg.Source.Kind)
	require.Equal(t, specs.Source{Declared: true, Path: pkg.Source.Value}, fn.Source())
}

// TestANENTRYSTARGETISITSLABELUNLESSITSAYSOTHERWISE — the one way to reach two
// resources that share a name in different namespaces.
func TestAReachTargetsItsLabelOrItsName(t *testing.T) {
	p := load(t)

	notify, _, err := p.Resource([]string{"shop"}, "function", "notify")
	require.NoError(t, err)

	targets := map[string]string{}
	for _, reach := range notify.Reaches("cache") {
		targets[reach.Label] = reach.Target()
	}
	require.Equal(t, map[string]string{"sessions": "sessions", "orders": "/orders"}, targets,
		"a reach without a path is its label; one with a path is the path")
}

// TestAHOSTISFOUNDBYTHENAMEACALLERTYPED, however they typed it.
func TestAHostIsMatchedCaseInsensitively(t *testing.T) {
	p := load(t)

	hosts := p.Hosts()
	require.NotEmpty(t, hosts, "the fixture declares ingress")

	// IT IS INDEXED BY THE FQDN and not by the resource's name: a caller
	// arrives with a name a resolver gave it, which is the host, and the
	// resource that answers is what the lookup hands back.
	var found bool
	for _, h := range hosts {
		if h.Fqdn == "" {
			continue
		}
		require.NotEmpty(t, p.At(h.Fqdn), "%q was not found by its own fqdn", h.Fqdn)
		require.NotEmpty(t, p.At(strings.ToUpper(h.Fqdn)), "a name is matched however it was typed")
		found = true
		break
	}
	require.True(t, found, "the fixture declares a host with an fqdn")
	require.Empty(t, p.At("nothing.example.invalid"))
}

// A path from the root is RefPath read backwards: what a consumer renders, any asker
// resolves back to the same place.
func TestAPathFromTheRootIsRefPathReadBackwards(t *testing.T) {
	type testCase struct {
		scope []string
		name  string
		want  string
	}
	for _, one := range []testCase{
		{nil, "nightly", "/nightly"},
		{[]string{"billing"}, "nightly", "/billing/nightly"},
		{[]string{"shop", "billing"}, "nightly", "/shop/billing/nightly"},
	} {
		path := specs.PathOf(one.scope, one.name)
		require.Equal(t, one.want, path)

		// The leading slash is the whole claim: an asker anywhere resolves it
		// to the same place.
		scope, name := specs.RefPath([]string{"somewhere", "else"}, path)
		require.Equal(t, one.scope, scope)
		require.Equal(t, one.name, name)
	}
}

// TestAHANDLEREADSBACKASWHATITWASBUILTFROM. Every consumer of a handle takes it
// apart again, and two spellings of one format agree by coincidence and diverge
// on the first edit to either — which is the argument Handle already makes about
// being here at all.
func TestAHandleReadsBackAsWhatItWasBuiltFrom(t *testing.T) {
	type testCase struct{ project, environment, id string }
	for _, one := range []testCase{
		{"shop", "prod", "QmSessions"},
		{"shop", "prod-shadow", "QmA"},
		{"a", "b", "c"},
	} {
		project, environment, id := specs.SplitHandle(specs.Handle(one.project, one.environment, one.id))
		require.Equal(t, one.project, project)
		require.Equal(t, one.environment, environment)
		require.Equal(t, one.id, id)
	}
}

// TestASHORTHANDLEANSWERSEMPTYRATHERTHANREFUSING, and the caller decides what
// that means: a name that resolves to nothing is a bug to report where the
// resource can be named.
func TestASplitHandleThatNamesNoDeployment(t *testing.T) {
	type testCase struct {
		handle                   string
		project, environment, id string
	}
	for _, one := range []testCase{
		{"", "", "", ""},
		{"nonsense", "nonsense", "", ""},
		{"shop/prod", "shop", "prod", ""},
		{"shop//QmA", "shop", "", "QmA"},
		// THE REST IS THE ID, slashes included: an addressed handle carries the
		// instance after the resource, and cutting at the third separator would
		// hand back a resource id that is not one.
		{"shop/prod/QmA/room-42", "shop", "prod", "QmA/room-42"},
	} {
		project, environment, id := specs.SplitHandle(one.handle)
		require.Equal(t, one.project, project, one.handle)
		require.Equal(t, one.environment, environment, one.handle)
		require.Equal(t, one.id, id, one.handle)
	}
}
