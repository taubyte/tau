package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	gatewayclient "github.com/taubyte/tau/services/gateway/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

func TestTheWholeChain(t *testing.T) {
	h := newHarness(t, Config{})

	w := h.do(t, http.MethodPost, "http://ask.example.com/", "a question")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "agent/support", w.Header().Get("X-Served"))

	seen := h.Workers.seen()
	require.Len(t, seen, 1)
	require.Equal(t, specs.Address{
		Project: "shop", Environment: "prod", Kind: "agent", Name: "support",
	}, seen[0].at)
	require.Equal(t, "POST", seen[0].req.Method)
	require.Equal(t, "/", seen[0].req.Path)
	require.Equal(t, []byte("a question"), seen[0].req.Body)
}

// A REQUEST NOTHING IS PLACED TO RUN IS ANSWERED 503 AT ONCE, saying so, and no worker
// is asked: not even the one discovery finds.
func TestARequestNothingIsPlacedToRunIsUnavailableAtOnce(t *testing.T) {
	h := newHarness(t, Config{})
	h.Placement.SetEvery(service.Worker, placements.Advice{})

	require.Eventually(t, func() bool {
		w := h.do(t, http.MethodPost, "http://ask.example.com/", "a question")
		return w.Code == http.StatusServiceUnavailable && strings.Contains(w.Body.String(), "no worker is placed to run this")
	}, 10*time.Second, 10*time.Millisecond, "the gateway never said nothing is placed")
	require.Empty(t, h.Workers.seen(), "a worker placement did not name was asked")
}

// A refusal says when nothing is placed to run what was asked, or placement cannot be
// asked; any other failure keeps the refusal's own words.
func TestARefusalSaysWhyNoWorkerWasAsked(t *testing.T) {
	require.Equal(t, "no worker is placed to run this", whyNot(fmt.Errorf("x: %w", placements.ErrNonePlaced), "could not"))
	require.Equal(t, "placement cannot be reached to say where this runs", whyNot(fmt.Errorf("%w: %w", placements.ErrUnreachable, errors.New("no route")), "could not"))
	require.Equal(t, "could not", whyNot(errors.New("the workload trapped"), "could not"))
}

func TestANameNobodyOwnsIsNotFound(t *testing.T) {
	h := newHarness(t, Config{})

	w := h.do(t, http.MethodGet, "http://nobody.example.com/", "")
	require.Equal(t, http.StatusNotFound, w.Code)
	require.NotContains(t, w.Body.String(), "shop")
	require.Empty(t, h.Workers.seen())
}

func TestAHostIsMatchedHoweverItWasTyped(t *testing.T) {
	h := newHarness(t, Config{})

	for _, host := range []string{"ask.example.com", "ASK.Example.com", "ask.example.com:8443", "ask.example.com."} {
		w := h.answered(t, func() *http.Request { return httptestRequest(http.MethodPost, "/", host) })
		require.Equal(t, http.StatusOK, w.Code, host)
	}
}

func TestTheMethodIsPartOfTheRoute(t *testing.T) {
	h := newHarness(t, Config{})

	w := h.do(t, http.MethodGet, "http://ask.example.com/", "")
	require.Equal(t, http.StatusMethodNotAllowed, w.Code)

	// `shop` serves only /checkout, so anything else at that name is a miss
	// rather than a method problem.
	w = h.do(t, http.MethodPost, "http://shop.example.com/nowhere", "")
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestAGeneratedNameLosesTheCloudsSegment(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: "tau.example.io"})
	h.Workers.hosting(t, tarball(t, shopSite))

	p, err := specs.Load(compiled(t))
	require.NoError(t, err)

	var generated string
	for _, host := range p.Hosts() {
		if host.Generated && host.Kind == "gateway" && host.Name == "storefront" {
			generated = host.In(placed("tau.example.io"))
		}
	}
	require.NotEmpty(t, generated)

	w := h.do(t, http.MethodGet, "http://"+generated+"/", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "<h1>storefront</h1>", w.Body.String(), "the website's files, at its generated name")
}

func TestTheHandlerResolvesInTheRightScope(t *testing.T) {
	h := newHarness(t, Config{})

	h.do(t, http.MethodPost, "http://ask.example.com/", "")
	require.Empty(t, h.Workers.seen()[0].at.Scope, "the gateway is at the root and the handler named no namespace")
}

func TestCorsEchoesTheOriginThatMatched(t *testing.T) {
	h := newHarness(t, Config{})

	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout", "",
		"Origin", "https://shop.example.com")
	require.Equal(t, "https://shop.example.com", w.Header().Get("Access-Control-Allow-Origin"))
	require.Contains(t, w.Header().Values("Vary"), "Origin")

	// cors is policy at the name, so it is set even on a failure; otherwise a 503 would
	// surface as a CORS error.
	require.Equal(t, http.StatusOK, w.Code)

	w = h.do(t, http.MethodPost, "http://shop.example.com/checkout", "",
		"Origin", "https://evil.example.com")
	require.Empty(t, w.Header().Get("Access-Control-Allow-Origin"),
		"cors is a browser's rule; the request is not refused here for it")
}

func TestAPreflightIsAnswered(t *testing.T) {
	h := newHarness(t, Config{})

	w := h.do(t, http.MethodOptions, "http://shop.example.com/checkout", "",
		"Origin", "https://shop.example.com",
		"Access-Control-Request-Method", "POST",
		"Access-Control-Request-Headers", "content-type")
	require.Equal(t, http.StatusNoContent, w.Code)
	require.Equal(t, "https://shop.example.com", w.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, "content-type", w.Header().Get("Access-Control-Allow-Headers"))
	require.Empty(t, h.Workers.seen(), "a preflight never reaches the workload")
}

func TestTheRateLimitIsTheAuthorsNumber(t *testing.T) {
	// `ask` is the fixture's tightest: 60 rpm, burst 10. A request the network failed
	// spent from it too, and was sent again, so a burst the network touched is spent
	// again from full, a minute on.
	h := newHarness(t, Config{})

	h.intact(t, func() error {
		h.clock.advance(time.Minute)
		for i := range 10 {
			w := h.do(t, http.MethodPost, "http://ask.example.com/", "")
			if w.Code == http.StatusTooManyRequests {
				return fmt.Errorf("request %d was refused as over the limit", i)
			}
			require.Equal(t, http.StatusOK, w.Code, "request %d", i)
		}

		w := h.do(t, http.MethodPost, "http://ask.example.com/", "")
		require.Equal(t, http.StatusTooManyRequests, w.Code)
		require.NotEmpty(t, w.Header().Get("Retry-After"))

		// And it refills: 60 per minute is one per second.
		h.clock.advance(2 * time.Second)
		w = h.do(t, http.MethodPost, "http://ask.example.com/", "")
		require.Equal(t, http.StatusOK, w.Code)
		return nil
	})
}

func TestAFailClosedTransformerThatCannotRunRefuses(t *testing.T) {
	h := newHarness(t, Config{})
	h.Workers.shapeErr = map[string]error{"redact": errors.New("the component would not start")}

	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout", "a card number")
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Empty(t, h.Workers.seen(), "and the body never reached the workload")
}

func TestATransformerShapesTheRequest(t *testing.T) {
	h := newHarness(t, Config{})
	h.Workers.shaped = map[string]*invoke.Outcome{
		"redact": {Forward: &invoke.Request{
			Method:  http.MethodPost,
			Path:    "/checkout",
			Headers: map[string][]string{"X-Redacted": {"yes"}},
			Body:    []byte("****"),
		}},
	}

	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout", "a card number")
	require.Equal(t, http.StatusOK, w.Code)

	asked := h.Workers.asked()
	require.Len(t, asked, 1)
	require.Equal(t, "redact", asked[0].at.Name)
	require.Empty(t, asked[0].at.Scope, "redact names no namespace, so it resolves in the gateway's")
	require.Equal(t, "a card number", string(asked[0].req.Body), "it saw the original")

	served := h.Workers.seen()
	require.Len(t, served, 1)
	require.Equal(t, "****", string(served[0].req.Body), "and the handler saw what it produced")
	require.Equal(t, []string{"yes"}, served[0].req.Headers["X-Redacted"])
}

// rerouting is the basic fixture with a second route on shop, stripping its prefix.
func rerouting(t *testing.T) []byte {
	t.Helper()
	c := decoded(t, compiled(t))
	strip := true
	var found bool
	for _, gw := range c.GetObject().GetGateway() {
		if gw.GetName() != "shop" {
			continue
		}
		found = true
		gw.Routes = append(gw.Routes, &pb.GatewayRoutesEntry{
			Path: "/orders", Match: "prefix", Methods: []string{"GET"}, StripPrefix: &strip,
			Handler: &pb.GatewayRoutesEntryHandler{Kind: "function", Name: "orders"},
		})
	}
	require.True(t, found)
	return encoded(t, c)
}

func TestARewrittenRequestIsRoutedAsRewritten(t *testing.T) {
	h := newHarnessOf(t, rerouting(t), Config{})
	h.Workers.shaped = map[string]*invoke.Outcome{
		"redact": {Forward: &invoke.Request{Method: http.MethodGet, Path: "/orders/7"}},
	}

	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "/checkout", h.Workers.asked()[0].req.Path, "the transformer saw the path as sent")

	served := h.Workers.seen()
	require.Len(t, served, 1)
	require.Equal(t, "orders", served[0].at.Name, "the route the rewrite matches serves it")
	require.Equal(t, "/7", served[0].req.Path, "and that route's prefix comes off")

	type testCase struct {
		to     invoke.Request
		status int
	}
	for _, c := range []testCase{
		{invoke.Request{Method: http.MethodPost, Path: "/orders/7"}, http.StatusMethodNotAllowed},
		{invoke.Request{Method: http.MethodGet, Path: "/gone"}, http.StatusNotFound},
	} {
		h.Workers.shaped["redact"] = &invoke.Outcome{Forward: &c.to}
		w := h.do(t, http.MethodPost, "http://shop.example.com/checkout", "")
		require.Equal(t, c.status, w.Code, "%s %s", c.to.Method, c.to.Path)
	}
	require.Len(t, h.Workers.seen(), 1, "a rewrite nothing serves reaches no handler")
}

func TestATransformerCanAnswerInsteadOfForwarding(t *testing.T) {
	h := newHarness(t, Config{})
	h.Workers.shaped = map[string]*invoke.Outcome{
		"redact": {Answer: &invoke.Response{
			Status:  http.StatusForbidden,
			Headers: map[string][]string{"X-Refused-By": {"redact"}},
			Body:    []byte("no card numbers here"),
		}},
	}

	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout", "a card number")
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Equal(t, "redact", w.Header().Get("X-Refused-By"))
	require.Equal(t, "no card numbers here", w.Body.String())
	require.Empty(t, h.Workers.seen(), "the handler never ran")
}

func TestARouterRoutedNameAsksItsRouter(t *testing.T) {
	h := newHarness(t, Config{})
	h.Workers.routing = map[string]*invoke.Routing{
		"edge-router": {To: &invoke.Destination{Kind: "function", Name: "picked"}},
	}

	w := h.do(t, http.MethodGet, "http://api.example.com/anything", "")
	require.Equal(t, http.StatusOK, w.Code)

	asked := h.Workers.asksRouted()
	require.Len(t, asked, 1, "the router was asked")
	require.Equal(t, "edge-router", asked[0].at.Name)
	require.Equal(t, "/anything", asked[0].req.Path, "and it saw the request")

	served := h.Workers.seen()
	require.Len(t, served, 1)
	require.Equal(t, "picked", served[0].at.Name, "the handler is the one it named")
}

func TestARouterCanAnswerWithoutAHandler(t *testing.T) {
	h := newHarness(t, Config{})
	h.Workers.routing = map[string]*invoke.Routing{
		"edge-router": {Answer: &invoke.Response{
			Status:  http.StatusFound,
			Headers: map[string][]string{"Location": {"/elsewhere"}},
		}},
	}

	w := h.do(t, http.MethodGet, "http://api.example.com/anything", "")
	require.Equal(t, http.StatusFound, w.Code)
	require.Equal(t, "/elsewhere", w.Header().Get("Location"))
	require.Empty(t, h.Workers.seen(), "no handler ran")
}

func TestARouterThatMatchesNothingIs404AndOneThatFailsIsNot(t *testing.T) {
	h := newHarness(t, Config{})
	h.Workers.routing = map[string]*invoke.Routing{
		"edge-router": {None: "no rule matched"},
	}
	require.Equal(t, http.StatusNotFound,
		h.do(t, http.MethodGet, "http://api.example.com/anything", "").Code)

	h.Workers.routing = nil
	h.Workers.routeErr = map[string]error{"edge-router": errors.New("the component would not start")}
	require.Equal(t, http.StatusServiceUnavailable,
		h.do(t, http.MethodGet, "http://api.example.com/anything", "").Code,
		"a router that could not be run must not read as a missing path")
}

func TestABodyLargerThanTheBudgetIsRefused(t *testing.T) {
	h := newHarness(t, Config{MaxBody: 8})

	w := h.do(t, http.MethodPost, "http://ask.example.com/", "more than eight bytes")
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	require.Empty(t, h.Workers.seen())
}

// A FULL WORKER RAN NOTHING, so the request goes on to the next worker placement
// advises, and the client never hears the first had no room.
func TestAFullWorkerHandsTheRequestOn(t *testing.T) {
	h := newHarnessWith(t, compiled(t), Config{}, setup{full: true})

	// A worker the network kept from being asked is passed over as a full one is, so
	// only a request the network left intact says which was asked.
	h.intact(t, func() error {
		require.Equal(t, http.StatusOK, h.do(t, http.MethodPost, "http://ask.example.com/", "").Code)
		return nil
	})
	require.Len(t, h.Full.seen(), 1, "the full worker was asked first")
	require.Len(t, h.Workers.seen(), 1, "the worker with room answered")
}

// The fixture's own ids, which is what placement knows each resource by.
var (
	supportAgent = specs.Handle("shop", "prod", "3011aa5b-db11-89f5-a04e-842c06d1683b")
	doormanGuard = specs.Handle("shop", "prod", "af29ff4e-81a7-8312-a5dc-f84560db074f")
	redactFilter = specs.Handle("shop", "prod", "797c21f6-a1f7-8fd2-b816-bf62fd33d1d7")
	apiService   = specs.Handle("shop", "prod", "fb541c6f-95ab-84b9-9524-aedc777b654c")
	edgeRouter   = specs.Handle("shop", "prod", "9abde29e-09f5-84f3-acc1-c0d77ed7a6f4")
	checkoutFunc = specs.Handle("shop", "prod", "b3c6aee6-e3c1-4dc9-9f9f-9eadb062307e")
)

// A WORKER HOLDING AN INSTANCE OF THE ROUTE'S HANDLER TAKES THE REQUEST, ahead of the
// deployment's top worker, which would have to start one.
func TestAWorkerWithAnInstanceOfTheHandlerTakesTheRequest(t *testing.T) {
	h := newHarnessWith(t, compiled(t), Config{}, setup{full: true})
	h.hot(supportAgent)

	// A placement the network kept from being asked leaves the deployment's advice, so
	// only a request the network left intact says which worker was asked.
	h.intact(t, func() error {
		require.Equal(t, http.StatusOK, h.do(t, http.MethodPost, "http://ask.example.com/", "").Code)
		return nil
	})
	require.Empty(t, h.Full.seen(), "the deployment's top worker was asked, though it holds no instance")
	require.Len(t, h.Workers.seen(), 1)
	require.Contains(t, h.Placement.Asked(), supportAgent)
}

// EVERY CALL THE GATEWAY MAKES NAMES ITS RESOURCE BY ITS HANDLE: the guard, the
// transformer, a handler reached over its port, the router and the function it
// chose. With the worker with room holding an instance of each, the full worker the
// deployment's advice puts first is asked nothing.
func TestEveryCallIsPlacedByItsResourcesHandle(t *testing.T) {
	h := newHarnessWith(t, compiled(t), Config{CloudFqdn: busCloud}, setup{full: true})
	handles := []string{doormanGuard, redactFilter, apiService, edgeRouter, checkoutFunc}
	for _, handle := range handles {
		h.hot(handle)
	}
	h.Workers.routing = map[string]*invoke.Routing{
		"edge-router": {To: &invoke.Destination{Kind: specs.KindFunction, Name: "checkout"}},
	}

	// A placement the network kept from being asked leaves the deployment's advice, so
	// only requests the network left intact say which worker was asked.
	presence, _ := busNamed(t, "presence", busCloud)
	h.intact(t, func() error {
		require.Equal(t, http.StatusUpgradeRequired, h.do(t, http.MethodGet, "http://"+presence+"/", "").Code)
		require.Equal(t, http.StatusOK, h.do(t, http.MethodPost, "http://shop.example.com/checkout", "an order").Code)
		require.Equal(t, http.StatusOK, h.do(t, http.MethodGet, "http://api.example.com/orders", "").Code)
		return nil
	})

	require.Len(t, h.Workers.guards(), 1)
	require.Len(t, h.Workers.asked(), 1)
	require.Len(t, h.Workers.asksRouted(), 1)
	require.Len(t, h.Workers.seen(), 2)
	require.Empty(t, h.Full.guards())
	require.Empty(t, h.Full.asked())
	require.Empty(t, h.Full.asksRouted())
	require.Empty(t, h.Full.seen())

	asked := h.Placement.Asked()
	for _, handle := range handles {
		require.Contains(t, asked, handle)
	}
}

func TestWhatTheWorkerSaysBecomesWhatTheClientIsTold(t *testing.T) {
	type testCase struct {
		err  error
		want int
	}
	for _, c := range []testCase{
		{specs.ErrNotFound, http.StatusNotFound},
		{manifests.ErrNotPublished, http.StatusNotFound},
		{invoke.ErrAtCapacity, http.StatusServiceUnavailable},
		{fmt.Errorf("%w: a tier that is not registered", worker.ErrNoRuntime), http.StatusBadGateway},
		// A failure the worker names nothing for crosses as one it cannot answer now.
		{errors.New("the workload would not start"), http.StatusServiceUnavailable},
	} {
		h := newHarness(t, Config{})
		h.Workers.fail(c.err)

		w := h.do(t, http.MethodPost, "http://ask.example.com/", "")
		require.Equal(t, c.want, w.Code, "%v", c.err)
		require.NotContains(t, w.Body.String(), "shop", "the client is told nothing about the deployment")
	}
}

func TestTheWorkersAnswerIsPassedThrough(t *testing.T) {
	h := newHarness(t, Config{})
	h.Workers.answer(&invoke.Response{
		Status:  http.StatusTeapot,
		Headers: map[string][]string{"Set-Cookie": {"a=1", "b=2"}},
		Body:    []byte("brewed"),
	})

	w := h.do(t, http.MethodPost, "http://ask.example.com/", "")
	require.Equal(t, http.StatusTeapot, w.Code)
	require.Equal(t, []string{"a=1", "b=2"}, w.Header().Values("Set-Cookie"))
	require.Equal(t, "brewed", w.Body.String())

	// A workload that said nothing about status gets 200 rather than 0.
	h.Workers.answer(&invoke.Response{Body: []byte("ok")})
	w = h.do(t, http.MethodPost, "http://ask.example.com/", "")
	require.Equal(t, http.StatusOK, w.Code)
}

// The gateway keeps no host table of its own: keeping names is manifests' reader's
// (services/manifests' Views), which drops an answer when its manifests says it moved,
// where a table here would serve the old owner for as long as its clock ran.
func TestTheGatewayKeepsNoHostTableOfItsOwn(t *testing.T) {
	h := newHarness(t, Config{})
	for range 3 {
		require.Equal(t, http.StatusOK, h.do(t, http.MethodPost, "http://ask.example.com/", "").Code)
	}
	require.Equal(t, 1, h.Gateway.Held())

	// The project gives the name up: the gateway follows as soon as manifests does.
	h.Reg.Publish(t, manifests.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: compiled(t)})
	require.Eventually(t, func() bool {
		return h.do(t, http.MethodPost, "http://ask.example.com/", "").Code == http.StatusNotFound
	}, 10*time.Second, 10*time.Millisecond)
}

// With no manifests to ask, a name is not missing: the host table is unreachable,
// until a manifests node is known.
func TestAnUnreachableHostTableIsNotAMissingName(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	s, err := New(in.For(t, gatewayclient.Descriptor.Name))
	require.NoError(t, err)
	in.Start(t, gatewayclient.Descriptor.Name, s)

	w := recorder()
	s.Handler().ServeHTTP(w, httptestRequest(http.MethodPost, "/", "ask.example.com"))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestARequestWithNoHostIsRefused(t *testing.T) {
	h := newHarness(t, Config{})

	r := httptestRequest(http.MethodGet, "/", "")
	r.Host = ""
	r.URL.Host = ""
	w := recorder()
	h.Gateway.Handler().ServeHTTP(w, r)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestStatusFor(t *testing.T) {
	type testCase struct {
		err  error
		want int
	}
	for _, c := range []testCase{
		{specs.ErrNotFound, http.StatusNotFound},
		{manifests.ErrNotPublished, http.StatusNotFound},
		{invoke.ErrAtCapacity, http.StatusServiceUnavailable},
		{context.DeadlineExceeded, http.StatusGatewayTimeout},
		{connect.NewError(connect.CodeNotFound, errors.New("gone")), http.StatusNotFound},
		{connect.NewError(connect.CodeResourceExhausted, errors.New("full")), http.StatusServiceUnavailable},
		{connect.NewError(connect.CodeDeadlineExceeded, errors.New("slow")), http.StatusGatewayTimeout},
		{connect.NewError(connect.CodeFailedPrecondition, errors.New("no tier")), http.StatusBadGateway},
		{errors.New("something else"), http.StatusBadGateway},
		// A node that says it cannot answer now, and a call whose answer was lost on
		// the way, are worth asking again; an unknown failure the node sent is not.
		{connect.NewWireError(connect.CodeUnavailable, errors.New("manifests is out")), http.StatusServiceUnavailable},
		{connect.NewError(connect.CodeUnavailable, errors.New("stream reset")), http.StatusServiceUnavailable},
		{connect.NewError(connect.CodeUnknown, errors.New("read message: stream reset")), http.StatusServiceUnavailable},
		{connect.NewWireError(connect.CodeUnknown, errors.New("the node broke")), http.StatusBadGateway},
		{fmt.Errorf("gateway: service/api on port %q: %w", "http", network.ErrReset), http.StatusServiceUnavailable},
		// No node of a service is known now, as in a partition.
		{fmt.Errorf("manifests: %w: /tau/manifests/v1", service.ErrNoneRuns), http.StatusServiceUnavailable},
		// Nothing placed to run it, or placement out of reach, now.
		{placements.ErrNonePlaced, http.StatusServiceUnavailable},
		{fmt.Errorf("%w: %w", placements.ErrUnreachable, errors.New("no route")), http.StatusServiceUnavailable},
		{worker.ErrNoneNamed, http.StatusServiceUnavailable},
		// Every worker asked for a port's connection said another might give it, the
		// last of them at capacity.
		{fmt.Errorf("placement: no worker took a connection for service/api: %w",
			fmt.Errorf("%w: %w: engine: at capacity", worker.ErrUnreachableNode, worker.ErrNoConnection)), http.StatusServiceUnavailable},
		// Every worker said another might, the last having no engine for the spec: no
		// node is shown to run it, and asking again changes nothing.
		{fmt.Errorf("placement: no worker took a connection for service/api: %w",
			fmt.Errorf("%w: %w: %w: %q", worker.ErrUnreachableNode, worker.ErrNoConnection, invoke.ErrNoRuntime, "oci")), http.StatusBadGateway},
		{fmt.Errorf("%w: %w", worker.ErrUnreachableNode, worker.ErrNoArtifact), http.StatusBadGateway},
	} {
		require.Equal(t, c.want, statusFor(c.err), "%v", c.err)
	}
}

// A host table the network cannot reach has said nothing about the name: the client
// is told to come back, and not that the gateway can do nothing.
func TestAHostTableTheNetworkCannotReachIsUnavailable(t *testing.T) {
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	servicetest.Gone(t, mn, in.Node, mn.Mock(t.Context()), manifests.Protocol)
	s, err := New(in.For(t, gatewayclient.Descriptor.Name))
	require.NoError(t, err)
	in.Start(t, gatewayclient.Descriptor.Name, s)

	w := recorder()
	s.Handler().ServeHTTP(w, httptestRequest(http.MethodPost, "/", "ask.example.com"))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestAnEnvironmentThatCannotBeRead(t *testing.T) {
	h := newHarness(t, Config{})

	// Manifests holds an object for the name that no reader can load.
	h.publish(t, []byte("not a compiled project"), "", "ask.example.com")

	require.Eventually(t, func() bool {
		return h.do(t, http.MethodPost, "http://ask.example.com/", "").Code == http.StatusBadGateway
	}, 10*time.Second, 10*time.Millisecond)
}

func TestANameOwnedWithNothingAtIt(t *testing.T) {
	h := newHarness(t, Config{})

	// Republish the same project claiming a name it does not serve.
	h.Reg.Publish(t, manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 2,
		Compiled: compiled(t), Hosts: []string{"stale.example.com"},
	})

	w := h.do(t, http.MethodGet, "http://stale.example.com/", "")
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Empty(t, h.Workers.seen())
}

func TestAProxysNameIsNotServedHere(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: "tau.example.io"})

	p, err := specs.Load(compiled(t))
	require.NoError(t, err)

	var proxy string
	for _, host := range p.Hosts() {
		if host.Kind == "proxy" {
			proxy = host.In(placed("tau.example.io"))
		}
	}
	require.NotEmpty(t, proxy)

	w := h.do(t, http.MethodGet, "http://"+proxy+"/", "")
	require.Equal(t, http.StatusNotFound, w.Code)
}

// meter records what crossed the edge, including everything refused before a
// worker was asked.
type meter struct {
	mu     sync.Mutex
	events []Accounted
}

func (m *meter) Record(_ context.Context, ev Accounted) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev)
}

// recorded is every event so far. An attachment is emitted when the socket closes,
// so its test waits for it.
func (m *meter) recorded() []Accounted {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Accounted(nil), m.events...)
}

func (m *meter) mark() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return []int{len(m.events)}
}

func (m *meter) rewind(mark []int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = m.events[:mark[0]]
}

func (m *meter) only(t *testing.T) Accounted {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	require.Len(t, m.events, 1)
	return m.events[0]
}

func TestAServedRequestIsAccounted(t *testing.T) {
	m := &meter{}
	h := newHarnessWith(t, compiled(t), Config{}, setup{meter: m})

	res := h.do(t, http.MethodPost, "http://ask.example.com/", "a body")
	require.Equal(t, http.StatusOK, res.Code)

	ev := m.only(t)
	require.Equal(t, OpServe, ev.Op)
	require.Equal(t, "ask.example.com", ev.Host)
	require.Equal(t, "shop", ev.Project)
	require.Equal(t, "prod", ev.Environment)
	require.Equal(t, http.StatusOK, ev.Status)
	require.Equal(t, int64(len("a body")), ev.In)
	require.Positive(t, ev.Out, "and what the workload answered with")
}

func TestAnUnknownNameIsAccountedAgainstNoProject(t *testing.T) {
	m := &meter{}
	h := newHarnessWith(t, compiled(t), Config{}, setup{meter: m})

	res := h.do(t, http.MethodGet, "http://nobody.example.com/", "")
	require.Equal(t, http.StatusNotFound, res.Code)

	ev := m.only(t)
	require.Equal(t, OpRefuse, ev.Op)
	require.Equal(t, "nobody.example.com", ev.Host)
	require.Empty(t, ev.Project)
	require.Equal(t, http.StatusNotFound, ev.Status)
}

func TestARefusedRouteIsAccounted(t *testing.T) {
	m := &meter{}
	h := newHarnessWith(t, compiled(t), Config{}, setup{meter: m})

	// The name has a POST-only route, so a GET is a 405 refusal a worker never hears
	// about.
	res := h.do(t, http.MethodGet, "http://ask.example.com/nothing-here", "")
	require.Equal(t, http.StatusMethodNotAllowed, res.Code)

	ev := m.only(t)
	require.Equal(t, OpRefuse, ev.Op)
	require.Equal(t, "shop", ev.Project, "the name resolved even though the route did not")
	require.Equal(t, http.StatusMethodNotAllowed, ev.Status)
}

func TestEveryExitIsAccounted(t *testing.T) {
	for name, url := range map[string]string{
		"unknown name": "http://nobody.example.com/",
		"no route":     "http://ask.example.com/nope",
		"served":       "http://ask.example.com/",
	} {
		m := &meter{}
		h := newHarnessWith(t, compiled(t), Config{}, setup{meter: m})
		h.do(t, http.MethodGet, url, "")

		ev := m.only(t)
		require.NotZero(t, ev.Status, name)
		require.NotZero(t, ev.Op, name)
	}
}

func TestNoMeterIsTheOrdinaryCase(t *testing.T) {
	h := newHarness(t, Config{})
	require.Equal(t, http.StatusOK, h.do(t, http.MethodPost, "http://ask.example.com/", "").Code)
}

func TestAWorkloadThatCannotServeIsLoggedWithItsReason(t *testing.T) {
	log := &said{}
	h := newHarnessWith(t, compiled(t), Config{}, setup{logger: log})
	h.Workers.fail(errors.New("the container answered nothing on 127.0.0.1:42759"))

	w := h.do(t, http.MethodPost, "http://ask.example.com/", "")

	require.Equal(t, http.StatusServiceUnavailable, w.Code, "a failure the worker names nothing for is one it cannot answer now")
	require.NotContains(t, w.Body.String(), "127.0.0.1", "the reason is the operator's, not the caller's")
	lines := log.said()
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "the container answered nothing on 127.0.0.1:42759")
	require.Contains(t, lines[0], "shop/prod")
}

// said keeps what a gateway logged, from whichever goroutine logged it.
type said struct {
	mu    sync.Mutex
	lines []string
}

func (s *said) Warnf(format string, args ...any) {
	s.mu.Lock()
	s.lines = append(s.lines, fmt.Sprintf(format, args...))
	s.mu.Unlock()
}

func (s *said) mark() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []int{len(s.lines)}
}

func (s *said) rewind(mark []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = s.lines[:mark[0]]
}

func (s *said) said() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lines...)
}

// undeclared is a body whose length the request does not state, as a chunked
// upload arrives.
type undeclared struct{ io.Reader }

func (undeclared) Close() error { return nil }

func TestABodyOfUnknownLengthIsStillBoundedAndReadWhole(t *testing.T) {
	h := newHarness(t, Config{MaxBody: 8})
	send := func(body string) *httptest.ResponseRecorder {
		return h.answered(t, func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "http://ask.example.com/", nil)
			r.Body, r.ContentLength = undeclared{strings.NewReader(body)}, -1
			return r
		})
	}

	require.Equal(t, http.StatusRequestEntityTooLarge, send("more than eight bytes").Code)
	require.Empty(t, h.Workers.seen())

	require.Equal(t, http.StatusOK, send("eight!!!").Code)
	require.Equal(t, []byte("eight!!!"), h.Workers.seen()[0].req.Body)
}

func TestARequestWithNoBodyHandsOnNone(t *testing.T) {
	h := newHarness(t, Config{})
	require.Equal(t, http.StatusOK, h.do(t, http.MethodPost, "http://ask.example.com/", "").Code)
	require.Empty(t, h.Workers.seen()[0].req.Body)

	require.Equal(t, http.StatusOK, h.do(t, http.MethodPost, "http://ask.example.com/", "exactly this").Code)
	require.Equal(t, []byte("exactly this"), h.Workers.seen()[1].req.Body, "a declared length is read whole")
}

func TestAResponsesHeadersReachTheClientCanonicalAndAppendedToWhatWasSet(t *testing.T) {
	w := httptest.NewRecorder()
	w.Header().Set("Vary", "Origin")
	writeTo(w, &invoke.Response{Status: 201, Headers: map[string][]string{
		"x-path": {"/"},
		"vary":   {"Accept"},
		"empty":  {},
	}, Body: []byte("ok")})

	require.Equal(t, 201, w.Code)
	require.Equal(t, []string{"/"}, w.Header()["X-Path"])
	require.Equal(t, []string{"Origin", "Accept"}, w.Header()["Vary"], "what the gateway set first is kept")
	require.NotContains(t, w.Header(), "Empty")

	values := []string{"a", "b", "c"}
	held := &invoke.Response{Headers: map[string][]string{"x-many": values[:2]}}
	w = httptest.NewRecorder()
	writeTo(w, held)
	w.Header().Add("X-Many", "added")
	require.Equal(t, []string{"a", "b", "c"}, values, "an Add after it does not write into the response's values")
}
