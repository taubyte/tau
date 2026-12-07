package gateway

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/utils/regex"
)

// Matching is tested directly: the cases are combinations no single fixture has.

func gw(name string, routes ...specs.GatewayRoutesEntry) candidate {
	return candidate{
		host:    specs.Host{Kind: "gateway", Name: name},
		gateway: specs.Gateway{Name: name, Routing: specs.GatewayRoutingRoutes, Routes: routes},
	}
}

func handler(kind, name string) specs.GatewayRoutesEntryHandler {
	return specs.GatewayRoutesEntryHandler{Kind: kind, Name: name}
}

func strip() *bool {
	on := true
	return &on
}

// A gateway's routes are tried in the order written: specificity decides nothing.
func TestTheFirstMatchingRouteAnswers(t *testing.T) {
	g := gw("g",
		specs.GatewayRoutesEntry{Path: "/api/v2", Match: "prefix", Handler: handler("function", "v2")},
		specs.GatewayRoutesEntry{Path: "/api", Methods: []string{"POST"}, Handler: handler("function", "write")},
		specs.GatewayRoutesEntry{Path: "/", Match: "prefix", Handler: handler("package", "shop")},
		specs.GatewayRoutesEntry{Path: "/api", Handler: handler("function", "never")},
	)

	type testCase struct{ path, method, want string }
	for _, c := range []testCase{
		{"/", "GET", "shop"},
		{"/about", "GET", "shop"},
		{"/api/orders", "POST", "write"},
		{"/api/orders", "GET", "shop"},
		{"/api/v2/orders", "GET", "v2"},
	} {
		m, found, _ := pick(&regex.Cache{}, g, c.path, c.method)
		require.True(t, found, c.path)
		require.Equal(t, c.want, m.handler().Name, "%s %s", c.method, c.path)
	}
}

func TestAnExactRouteClaimsNothingBelowIt(t *testing.T) {
	g := gw("g",
		specs.GatewayRoutesEntry{Path: "/api/v2/orders", Match: "exact", Handler: handler("function", "exact")},
		specs.GatewayRoutesEntry{Path: "/api/v2/orders", Match: "prefix", Handler: handler("function", "prefixed")},
	)

	m, found, _ := pick(&regex.Cache{}, g, "/api/v2/orders", "GET")
	require.True(t, found)
	require.Equal(t, "exact", m.handler().Name)

	m, found, _ = pick(&regex.Cache{}, g, "/api/v2/orders/1", "GET")
	require.True(t, found)
	require.Equal(t, "prefixed", m.handler().Name)
}

func TestAPrefixIsSegmentwise(t *testing.T) {
	g := gw("api", specs.GatewayRoutesEntry{Path: "/api", Match: "prefix", Handler: handler("function", "api")})

	_, found, _ := pick(&regex.Cache{}, g, "/apiary", "GET")
	require.False(t, found)

	_, found, _ = pick(&regex.Cache{}, g, "/api", "GET")
	require.True(t, found)

	_, found, _ = pick(&regex.Cache{}, g, "/api/", "GET")
	require.True(t, found)

	// A trailing slash on the declared path means the same route.
	trailing := gw("api", specs.GatewayRoutesEntry{Path: "/api/", Match: "prefix", Handler: handler("function", "api")})
	_, found, _ = pick(&regex.Cache{}, trailing, "/api/orders", "GET")
	require.True(t, found)
}

func TestARegexRouteMatchesAndABrokenOneMatchesNothing(t *testing.T) {
	g := gw("re",
		specs.GatewayRoutesEntry{Path: `^/u/[0-9+$`, Match: "regex", Handler: handler("function", "never")},
		specs.GatewayRoutesEntry{Path: `^/u/[0-9]+$`, Match: "regex", Handler: handler("function", "user")},
	)

	// A pattern that does not compile matches nothing rather than taking down
	// the gateway's other routes.
	m, found, _ := pick(&regex.Cache{}, g, "/u/42", "GET")
	require.True(t, found)
	require.Equal(t, "user", m.handler().Name)

	_, found, _ = pick(&regex.Cache{}, g, "/u/abc", "GET")
	require.False(t, found)
}

func TestAMethodMissIsNotAPathMiss(t *testing.T) {
	g := gw("api", specs.GatewayRoutesEntry{Path: "/api", Match: "prefix", Methods: []string{"GET", "HEAD"},
		Handler: handler("function", "api")})

	_, found, methodOnly := pick(&regex.Cache{}, g, "/api", "POST")
	require.False(t, found)
	require.True(t, methodOnly)

	_, found, methodOnly = pick(&regex.Cache{}, g, "/nowhere", "POST")
	require.False(t, found)
	require.False(t, methodOnly)

	// Case does not matter, and an empty list is every method.
	_, found, _ = pick(&regex.Cache{}, g, "/api", "get")
	require.True(t, found)

	any := gw("any", specs.GatewayRoutesEntry{Path: "/", Handler: handler("function", "f")})
	for _, method := range []string{"GET", "POST", "DELETE", "PROPFIND"} {
		_, found, _ = pick(&regex.Cache{}, any, "/x", method)
		require.True(t, found, method)
	}
}

func TestAGatewayRoutedByAFunctionAnswersEverything(t *testing.T) {
	router := candidate{
		host:    specs.Host{Kind: "gateway", Name: "zz"},
		gateway: specs.Gateway{Name: "zz", Routing: specs.GatewayRoutingRouter, Router: "edge"},
	}

	for _, method := range []string{"GET", "POST"} {
		m, found, _ := pick(&regex.Cache{}, router, "/anything", method)
		require.True(t, found, method)
		name, _ := m.router()
		require.Equal(t, "edge", name)
	}

	m, _, _ := pick(&regex.Cache{}, gw("site", specs.GatewayRoutesEntry{Path: "/", Handler: handler("package", "shop")}), "/x", "GET")
	name, _ := m.router()
	require.Empty(t, name, "a gateway with routes has no router")
}

func TestAGatewayWithNoRoutesAnswersNothing(t *testing.T) {
	_, found, _ := pick(&regex.Cache{}, gw("empty"), "/anything", "GET")
	require.False(t, found)
}

func TestARewrittenRequestIsReroutedWithinItsGateway(t *testing.T) {
	g := gw("g",
		specs.GatewayRoutesEntry{Path: "/old", StripPrefix: strip(), Handler: handler("function", "old")},
		specs.GatewayRoutesEntry{Path: "/new", Methods: []string{"GET"}, Handler: handler("function", "new")},
	)

	m, found, _ := pick(&regex.Cache{}, g, "/old/x", "GET")
	require.True(t, found)
	require.Equal(t, "old", m.handler().Name)

	again, found, _ := m.reroute(&regex.Cache{}, "/new/x", "GET")
	require.True(t, found)
	require.Equal(t, "new", again.handler().Name)
	require.False(t, again.Strip, "the route it lands on decides the strip")

	_, found, methodOnly := m.reroute(&regex.Cache{}, "/new/x", "POST")
	require.False(t, found)
	require.True(t, methodOnly)

	_, found, methodOnly = m.reroute(&regex.Cache{}, "/gone", "GET")
	require.False(t, found)
	require.False(t, methodOnly)
}

func TestStripPrefix(t *testing.T) {
	stripping := gw("docs", specs.GatewayRoutesEntry{Path: "/docs", Match: "prefix", StripPrefix: strip(),
		Handler: handler("package", "docs")})
	m, found, _ := pick(&regex.Cache{}, stripping, "/docs/guide", "GET")
	require.True(t, found)
	require.Equal(t, "/guide", m.stripped("/docs/guide"))
	require.Equal(t, "/", m.stripped("/docs"), "the mount point itself becomes the root")

	keeping := gw("docs", specs.GatewayRoutesEntry{Path: "/docs", Match: "prefix", Handler: handler("service", "api")})
	m, _, _ = pick(&regex.Cache{}, keeping, "/docs/guide", "GET")
	require.Equal(t, "/docs/guide", m.stripped("/docs/guide"), "passing it through unchanged surprises nobody")

	root := gw("root", specs.GatewayRoutesEntry{Path: "/", StripPrefix: strip(), Handler: handler("package", "shop")})
	m, _, _ = pick(&regex.Cache{}, root, "/about", "GET")
	require.Equal(t, "/about", m.stripped("/about"), "there is nothing to strip off the root")
}

func TestTheHandlersScope(t *testing.T) {
	inNamespace := candidate{
		host: specs.Host{Kind: "gateway", Name: "g", Scope: []string{"shop"}},
		gateway: specs.Gateway{Name: "g", Routes: []specs.GatewayRoutesEntry{{
			Path: "/", Handler: handler("function", "notify"),
		}}},
	}
	m, found, _ := pick(&regex.Cache{}, inNamespace, "/", "GET")
	require.True(t, found)
	require.Equal(t, []string{"shop"}, m.address("shop", "prod").Scope,
		"the gateway's own scope, because the handler named none")

	elsewhere := candidate{
		host: specs.Host{Kind: "gateway", Name: "g", Scope: []string{"shop"}},
		gateway: specs.Gateway{Name: "g", Routes: []specs.GatewayRoutesEntry{{
			Path: "/", Handler: specs.GatewayRoutesEntryHandler{Kind: "function", Name: "/billing/invoice"},
		}}},
	}
	m, _, _ = pick(&regex.Cache{}, elsewhere, "/", "GET")
	at := m.address("shop", "prod")
	require.Equal(t, []string{"billing"}, at.Scope)
	require.Equal(t, "invoice", at.Name)

	below := candidate{
		host: specs.Host{Kind: "gateway", Name: "g", Scope: []string{"shop"}},
		gateway: specs.Gateway{Name: "g", Routes: []specs.GatewayRoutesEntry{{
			Path: "/", Handler: specs.GatewayRoutesEntryHandler{Kind: "function", Name: "eu/invoice"},
		}}},
	}
	m, _, _ = pick(&regex.Cache{}, below, "/", "GET")
	require.Equal(t, []string{"shop", "eu"}, m.address("shop", "prod").Scope, "a relative path is below the gateway")
}

func TestARouterIsTheGateways(t *testing.T) {
	m := match{gateway: specs.Gateway{Routing: specs.GatewayRoutingRouter, Router: "everything"}}

	name, _ := m.router()
	require.Equal(t, "everything", name)
}

func TestTheAuthorizerIsReadWhereTheCompilerPutsIt(t *testing.T) {
	c, err := schema.New(schema.WithLocal("../../instance/dream/projects/with/bus"), schema.WithBranch("main"), schema.WithProject("shop"))
	require.NoError(t, err)
	obj, _, err := c.Compile(context.Background())
	require.NoError(t, err)
	c2, err := specs.Map(obj)
	require.NoError(t, err)
	p, err := specs.Of(c2)
	require.NoError(t, err)

	front, _, err := p.Resource(nil, specs.KindGateway, "front")
	require.NoError(t, err)
	name, scope := match{candidate: candidate{gateway: specs.ReadGateway(front)}}.guard()
	require.Equal(t, "doorman", name, "the gateway's authorizer, as compiled")
	require.Nil(t, scope, "a bare name, so the gateway's own scope")

	name, scope = match{candidate: candidate{
		host:    specs.Host{Scope: []string{"edge"}},
		gateway: specs.Gateway{Authorizer: "/shop/everything"},
	}}.guard()
	require.Equal(t, "everything", name)
	require.Equal(t, []string{"shop"}, scope)

	name, _ = match{}.guard()
	require.Empty(t, name, "nothing guards it")
}
