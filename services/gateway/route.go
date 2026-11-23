package gateway

import (
	"strings"

	"github.com/taubyte/tau/utils/regex"

	"github.com/taubyte/tau/pkg/specs"
)

// A gateway resource is an ordered list of routes, the first matching a request
// answering it, or one router deciding for every request. Several gateways may
// answer on one name: each offers its first matching route, and the most specific
// of those wins.

// candidate is one gateway resource that answers on the requested name.
type candidate struct {
	host    specs.Host
	gateway specs.Gateway
}

// match is the winning route, decomposed.
type match struct {
	candidate

	// route is the one that answered; zero when the gateway routes with a function.
	route specs.GatewayRoutesEntry

	// Path is what the route declared; Strip says the matched prefix comes off
	// before the request is handed on.
	Path  string
	Strip bool
}

// handler is what serves the winning route: its kind, name and namespace, as
// the route declared them.
func (m match) handler() specs.GatewayRoutesEntryHandler { return m.route.Handler }

// pick chooses the route that serves this request.
//
// It answers three different things and they are not the same:
//
//	found      the request is served
//	methodOnly a route matched the path and not the method — 405, not 404,
//	           because saying "no such page" for a POST to a GET-only route
//	           sends a caller looking for a bug in their URL
//	neither    404
func pick(patterns *regex.Cache, candidates []candidate, path, method string) (m match, found, methodOnly bool) {
	best := -1
	for _, c := range candidates {
		route, score, ok, methodMiss := c.first(patterns, path, method)
		methodOnly = methodOnly || methodMiss
		if !ok {
			continue
		}

		// The most specific wins, ties broken by name, so every node resolves the same
		// way.
		if best >= 0 && (score < best || score == best && c.host.Name >= m.host.Name) {
			continue
		}
		best = score
		m = match{
			candidate: c,
			route:     route,
			Path:      route.Path,
			Strip:     route.StripPrefix != nil && *route.StripPrefix,
		}
	}

	if best < 0 {
		return match{}, false, methodOnly
	}
	return m, true, false
}

// first is the route of this gateway answering a request: the first, in the order
// written, matching its path and method, and how specifically it matched the path.
// methodOnly says a route matched the path and not the method. A gateway routed by a
// function answers everything, at score 0, below every route of another gateway at
// the name: the function is the fallback.
func (c candidate) first(patterns *regex.Cache, path, method string) (route specs.GatewayRoutesEntry, score int, found, methodOnly bool) {
	if c.gateway.Routing == specs.GatewayRoutingRouter {
		return specs.GatewayRoutesEntry{}, 0, true, false
	}
	for _, r := range c.gateway.Routes {
		s, ok := pathScore(patterns, r.Match, r.Path, path)
		if !ok {
			continue
		}
		if !methodAllowed(r.Methods, method) {
			methodOnly = true
			continue
		}
		return r, s, true, false
	}
	return specs.GatewayRoutesEntry{}, 0, false, methodOnly
}

// reroute is the route of the same gateway answering path and method instead.
func (m match) reroute(patterns *regex.Cache, path, method string) (match, bool, bool) {
	route, _, found, methodOnly := m.candidate.first(patterns, path, method)
	if !found {
		return m, false, methodOnly
	}
	m.route, m.Path, m.Strip = route, route.Path, route.StripPrefix != nil && *route.StripPrefix
	return m, true, false
}

// pathScore says whether a route matches and how specifically. An exact match beats
// every prefix and a longer prefix beats a shorter one, so `/` is a catch-all that
// does not swallow `/api`.
func pathScore(patterns *regex.Cache, kind, declared, path string) (int, bool) {
	switch kind {
	case specs.GatewayRoutesEntryMatchExact:
		if declared == path {
			return 1 << 20, true
		}
	case specs.GatewayRoutesEntryMatchRegex:
		re, err := patterns.Compile(declared)
		if err != nil {
			// A route whose pattern does not compile matches nothing. It is
			// not an error here: refusing the whole request would take down
			// the other routes at this name for a mistake in one of them.
			return 0, false
		}
		if re.MatchString(path) {
			// Between an exact match and a prefix: a pattern is deliberate,
			// but it says nothing about how much of the path it claims.
			return 1 << 19, true
		}
	default: // prefix, and the vocabulary's default
		if prefixMatches(declared, path) {
			return len(declared), true
		}
	}
	return 0, false
}

// prefixMatches is a segment prefix: `/api` must not match `/apiary`.
func prefixMatches(declared, path string) bool {
	if declared == "" || declared == "/" {
		return true
	}
	declared = strings.TrimSuffix(declared, "/")
	if path == declared {
		return true
	}
	return strings.HasPrefix(path, declared+"/")
}

// methodAllowed reads the route's method list. An empty list is every method,
// which is what the vocabulary says omitting it means.
func methodAllowed(methods []string, method string) bool {
	if len(methods) == 0 {
		return true
	}
	for _, m := range methods {
		if strings.EqualFold(m, method) {
			return true
		}
	}
	return false
}

// stripped is the path handed on, with the matched prefix removed if the route
// asked for it. A site built for / mounted at /docs needs it, or every page 404s.
func (m match) stripped(path string) string {
	if !m.Strip || m.Path == "" || m.Path == "/" {
		return path
	}
	out := strings.TrimPrefix(path, strings.TrimSuffix(m.Path, "/"))
	if out == "" {
		return "/"
	}
	return out
}

// address is where the request goes: the handler's kind and name, in the scope
// the route named — the handler's own `namespace`, or the gateway's if it said
// nothing.
func (m match) address(projectName, environment string) specs.Address {
	scope := m.host.Scope
	handler := m.handler()
	if declared := handler.Namespace; declared != "" {
		scope = splitScope(declared)
	}
	return specs.Address{
		Project:     projectName,
		Environment: environment,
		Scope:       scope,
		Kind:        handler.Kind,
		Name:        handler.Name,
	}
}

// splitScope turns "/shop/local" into the chain a lookup takes. An empty or "/"
// namespace is the project root, which is what the vocabulary says an omitted
// one means.
func splitScope(namespace string) []string {
	namespace = strings.Trim(namespace, "/")
	if namespace == "" {
		return nil
	}
	return strings.Split(namespace, "/")
}

// guard is the gateway's authorizer, asked whichever route answers.
func (m match) guard() (name string, scope []string) {
	return m.gateway.Authorizer.Name, scopeOrNil(m.gateway.Authorizer.Namespace)
}

// router is the function that decides where every request to this gateway goes, and
// the scope to resolve it in; an empty name when the gateway has routes.
func (m match) router() (name string, scope []string) {
	if m.gateway.Routing == specs.GatewayRoutingRouter {
		return m.gateway.Router.Name, scopeOrNil(m.gateway.Router.Namespace)
	}
	return "", nil
}

// scopeOrNil is a declared namespace as a chain, or nil to mean "the asking
// resource's own" — which is not the same as the project root.
func scopeOrNil(namespace string) []string {
	if namespace == "" {
		return nil
	}
	return splitScope(namespace)
}
