package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"

	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
	worker "github.com/taubyte/tau/services/worker/client"
)

// The four worlds a gateway and a proxy reach a worker through: transformer, router,
// proxy router, proxy authorizer. Each arm crosses the wire, a malformed answer is
// refused, and a function built for another world is refused at the resolve.

// The fake tier answers each world from what it was handed, so a test can steer
// it to every arm. A path, a peek or a chunk naming an arm picks that arm;
// `neither` picks none, which is the malformed answer; `fail` is a tier error.

func (i *fakeInstance) Transform(_ context.Context, req *invoke.Request) (*invoke.Outcome, error) {
	switch req.Path {
	case "/answer":
		return &invoke.Outcome{Answer: &invoke.Response{Status: 418, Headers: map[string][]string{"X-Seen": {req.Method}}, Body: req.Body}}, nil
	case "/neither":
		return &invoke.Outcome{}, nil
	case "/fail":
		return nil, errors.New("the transformer trapped")
	}
	return &invoke.Outcome{Forward: &invoke.Request{Method: req.Method, Path: req.Path + "/shaped", Headers: req.Headers, Body: req.Body}}, nil
}

func (i *fakeInstance) Route(_ context.Context, req *invoke.Request) (*invoke.Routing, error) {
	switch req.Path {
	case "/answer":
		return &invoke.Routing{Answer: &invoke.Response{Status: 302, Headers: map[string][]string{"Location": {"/elsewhere"}}}}, nil
	case "/none":
		return &invoke.Routing{None: "nothing here answers " + req.Path}, nil
	case "/neither":
		return &invoke.Routing{}, nil
	case "/fail":
		return nil, errors.New("the router trapped")
	}
	return &invoke.Routing{To: &invoke.Destination{Kind: "function", Namespace: "/shop", Name: "checkout"}}, nil
}

func (i *fakeInstance) Direct(_ context.Context, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	switch string(peeked) {
	case "more":
		return &invoke.Direction{More: 8}, nil
	case "refuse":
		return &invoke.Direction{Refused: "not from " + conn.Source}, nil
	case "neither":
		return &invoke.Direction{}, nil
	case "fail":
		return nil, errors.New("the proxy router trapped")
	}
	return &invoke.Direction{To: &invoke.Endpoint{Kind: "service", Namespace: "/shop", Name: "db", Port: conn.Host}}, nil
}

// Resolve answers a zone's resolver question: `absent.` is NXDOMAIN, `empty.` nothing
// of that type, `neither.` no answer at all, `fail.` a tier error.
func (r *fakeRuntime) Resolve(_ context.Context, spec invoke.Spec, q invoke.Question) (*invoke.Resolution, error) {
	switch q.Name {
	case "absent.":
		return &invoke.Resolution{}, nil
	case "empty.":
		return &invoke.Resolution{Exists: true}, nil
	case "neither.":
		return nil, nil
	case "fail.":
		return nil, errors.New("the resolver trapped")
	}
	return &invoke.Resolution{Exists: true, Records: []string{q.Name + " 60 IN " + q.Type + " 203.0.113.9", "asked " + spec.Runtime}}, nil
}

func (i *fakeInstance) Authorize(_ context.Context, conn *invoke.Connection) (*invoke.Verdict, error) {
	switch conn.ServerName {
	case "refuse":
		return &invoke.Verdict{Refused: "not from " + conn.Source}, nil
	case "neither":
		return nil, nil
	case "fail":
		return nil, errors.New("the proxy authorizer trapped")
	}
	return &invoke.Verdict{}, nil
}

// worldsHarness is a worker over a project holding one function per world, and a
// handler to name where a world was wanted.
func worldsHarness(t *testing.T) (*harness, *worker.Client) {
	t.Helper()
	fn := func(id, world, call string) string {
		return "id: " + id + "\npackage: code\nimplements: " + world + "\nexecution:\n    call: " + call + "\n    timeout: 5s\n    memory: 16MB\n"
	}
	h := build(t, Config{}, resolvers()...)
	h.Manifests.Table = publishedDocs(t, map[string]string{
		"/package/code.yaml":     "id: 7a1b7561-cb3d-8210-accc-7163dcf4c182\nwasm: {}\n",
		"/function/redact.yaml":  fn("3a65f0e1-20b4-84dd-82a4-795e74d32712", "gateway-transformer", "transform"),
		"/function/edge.yaml":    fn("5f541f51-cda8-8b93-9cce-e66a827cf714", "gateway-router", "route"),
		"/function/picker.yaml":  fn("0a53f767-efb6-870a-9d4a-0bf9a0580870", "proxy-router", "direct"),
		"/function/bouncer.yaml": fn("b3f4e15e-0c1a-850f-b25e-1e86806bf07b", "proxy-authorizer", "authorize"),
		"/function/zoner.yaml":   fn("6b1c4a93-52de-8d07-b3f1-0e84a2c9d571", "dns-resolver", "resolve"),
		"/function/plain.yaml":   fn("27518372-19f1-8f30-ba73-69bb7e29fbb0", "handler", "handle"),
	})
	return h, newWorkerClient(t, h)
}

func fn(name string) worker.Callee {
	return worker.Callee{Address: specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindFunction, Name: name}}
}

// transformed and looked are calls through the worker's client as its callers
// make them: sent again while the answer is one to send again.
func transformed(t *testing.T, c *worker.Client, at worker.Callee, req *invoke.Request) (*invoke.Outcome, error) {
	return rpctest.Again(t, func() (*invoke.Outcome, error) { return c.Transform(t.Context(), at, req) })
}

func looked(t *testing.T, c *worker.Client, at worker.Callee, q invoke.Question) (*invoke.Resolution, error) {
	return rpctest.Again(t, func() (*invoke.Resolution, error) { return c.Lookup(t.Context(), at, q) })
}

// intactly is call as a run the network carried intact between from and the worker
// answered it. A workload's own failure crosses the wire as Unavailable, as a fault
// does, so it is told apart by the run rather than sent again.
func intactly[T any](t *testing.T, h *harness, from peer.Node, call func() (T, error)) (T, error) {
	t.Helper()
	for {
		before := h.mn.Faulted(from.ID(), h.ServerHost.ID())
		v, err := call()
		if h.mn.Faulted(from.ID(), h.ServerHost.ID()) == before {
			return v, err
		}
	}
}

func TestATransformerForwardsOrAnswersOverTheWire(t *testing.T) {
	h, c := worldsHarness(t)

	out, err := transformed(t, c, fn("redact"), &invoke.Request{
		Method: "POST", Path: "/orders", Headers: map[string][]string{"X-Trace": {"abc"}}, Body: []byte("order"),
	})
	require.NoError(t, err)
	require.Nil(t, out.Answer)
	require.Equal(t, &invoke.Request{Method: "POST", Path: "/orders/shaped", Headers: map[string][]string{"X-Trace": {"abc"}}, Body: []byte("order")}, out.Forward)

	out, err = transformed(t, c, fn("redact"), &invoke.Request{Method: "GET", Path: "/answer", Body: []byte("no")})
	require.NoError(t, err)
	require.Nil(t, out.Forward)
	require.Equal(t, 418, out.Answer.Status)
	require.Equal(t, []string{"GET"}, out.Answer.Headers["X-Seen"])
	require.Equal(t, []byte("no"), out.Answer.Body)

	_, err = transformed(t, c, fn("redact"), &invoke.Request{Path: "/neither"})
	require.ErrorIs(t, err, ErrNoOutcome, "neither arm is a malformed answer, not a default")

	tc, from := newWorkerClientFrom(t, h, h.ServerHost)
	_, err = intactly(t, h, from, func() (*invoke.Outcome, error) {
		return tc.Transform(t.Context(), fn("redact"), &invoke.Request{Path: "/fail"})
	})
	require.ErrorContains(t, err, "the transformer trapped")
	require.ErrorIs(t, err, invoke.ErrRan, "a transformer that trapped ran, and says so over the wire")

	_, err = transformed(t, c, fn("plain"), nil)
	require.ErrorIs(t, err, ErrNoTarget, "a handler named as a transformer is refused at the resolve")
	require.ErrorContains(t, err, `plain implements "handler" rather than a transformer`)

	_, err = transformed(t, c, fn("nope"), nil)
	require.ErrorIs(t, err, specs.ErrNotFound)
}

func TestARouterDecidesOverTheWire(t *testing.T) {
	_, c := worldsHarness(t)

	out, err := c.Route(t.Context(), fn("edge"), &invoke.Request{Method: "GET", Path: "/orders"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Routing{To: &invoke.Destination{Kind: "function", Namespace: "/shop", Name: "checkout"}}, out)

	out, err = c.Route(t.Context(), fn("edge"), &invoke.Request{Path: "/answer"})
	require.NoError(t, err)
	require.Equal(t, 302, out.Answer.Status)
	require.Equal(t, []string{"/elsewhere"}, out.Answer.Headers["Location"])

	out, err = c.Route(t.Context(), fn("edge"), &invoke.Request{Path: "/none"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Routing{None: "nothing here answers /none"}, out, "none is a decision, not a failure")

	_, err = c.Route(t.Context(), fn("edge"), &invoke.Request{Path: "/neither"})
	require.ErrorIs(t, err, ErrNoOutcome)

	_, err = c.Route(t.Context(), fn("edge"), &invoke.Request{Path: "/fail"})
	require.ErrorContains(t, err, "the router trapped")
	require.ErrorIs(t, err, invoke.ErrRan)

	_, err = c.Route(t.Context(), fn("redact"), nil)
	require.ErrorIs(t, err, ErrNoTarget)
	require.ErrorContains(t, err, `redact implements "gateway-transformer" rather than a router`)

	_, err = c.Route(t.Context(), fn("nope"), nil)
	require.ErrorIs(t, err, specs.ErrNotFound)
}

func TestAProxyRouterDirectsOverTheWire(t *testing.T) {
	_, c := worldsHarness(t)
	conn := &invoke.Connection{Source: "203.0.113.7:5000", Host: "postgres", Protocol: "tcp", Transport: "tcp", ServerName: "db.example.com"}

	out, err := c.Direct(t.Context(), fn("picker"), conn, []byte("hello"))
	require.NoError(t, err)
	require.Equal(t, &invoke.Direction{To: &invoke.Endpoint{Kind: "service", Namespace: "/shop", Name: "db", Port: "postgres"}}, out,
		"the connection crossed the wire: its host came back as the port")

	out, err = c.Direct(t.Context(), fn("picker"), conn, []byte("more"))
	require.NoError(t, err)
	require.Equal(t, &invoke.Direction{More: 8}, out)

	out, err = c.Direct(t.Context(), fn("picker"), conn, []byte("refuse"))
	require.NoError(t, err)
	require.Equal(t, &invoke.Direction{Refused: "not from 203.0.113.7:5000"}, out)

	_, err = c.Direct(t.Context(), fn("picker"), nil, []byte("neither"))
	require.ErrorIs(t, err, ErrNoOutcome)

	_, err = c.Direct(t.Context(), fn("picker"), conn, []byte("fail"))
	require.ErrorContains(t, err, "the proxy router trapped")
	require.ErrorIs(t, err, invoke.ErrRan)

	_, err = c.Direct(t.Context(), fn("edge"), conn, nil)
	require.ErrorIs(t, err, ErrNoTarget)
	require.ErrorContains(t, err, `edge implements "gateway-router" rather than a proxy router`)

	_, err = c.Direct(t.Context(), fn("nope"), conn, nil)
	require.ErrorIs(t, err, specs.ErrNotFound)
}

func TestAProxyAuthorizerDecidesOverTheWire(t *testing.T) {
	_, c := worldsHarness(t)

	out, err := c.Authorize(t.Context(), fn("bouncer"), &invoke.Connection{Source: "203.0.113.7:5000", ServerName: "db.example.com"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Verdict{}, out, "an allow crosses the wire as an allow")

	out, err = c.Authorize(t.Context(), fn("bouncer"), &invoke.Connection{Source: "203.0.113.7:5000", ServerName: "refuse"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Verdict{Refused: "not from 203.0.113.7:5000"}, out, "the connection crossed the wire: its source came back")

	_, err = c.Authorize(t.Context(), fn("bouncer"), nil)
	require.NoError(t, err, "a connection nothing is known about is still asked about")

	_, err = c.Authorize(t.Context(), fn("bouncer"), &invoke.Connection{ServerName: "neither"})
	require.ErrorIs(t, err, ErrNoOutcome)

	_, err = c.Authorize(t.Context(), fn("bouncer"), &invoke.Connection{ServerName: "fail"})
	require.ErrorContains(t, err, "the proxy authorizer trapped")
	require.ErrorIs(t, err, invoke.ErrRan)

	_, err = c.Authorize(t.Context(), fn("picker"), nil)
	require.ErrorIs(t, err, ErrNoTarget)
	require.ErrorContains(t, err, `picker implements "proxy-router" rather than a proxy authorizer`)

	_, err = c.Authorize(t.Context(), fn("nope"), nil)
	require.ErrorIs(t, err, specs.ErrNotFound)
}

func TestADnsResolverAnswersOverTheWire(t *testing.T) {
	h, c := worldsHarness(t)

	out, err := looked(t, c, fn("zoner"), invoke.Question{Name: "geo.example.com.", Type: "A"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Resolution{Exists: true, Records: []string{"geo.example.com. 60 IN A 203.0.113.9", "asked wasm"}}, out,
		"the question crossed the wire and the spec's own tier answered it")

	out, err = looked(t, c, fn("zoner"), invoke.Question{Name: "absent.", Type: "A"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Resolution{}, out, "absent is an answer")

	out, err = looked(t, c, fn("zoner"), invoke.Question{Name: "empty.", Type: "MX"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Resolution{Exists: true}, out)

	_, err = looked(t, c, fn("zoner"), invoke.Question{Name: "neither.", Type: "A"})
	require.ErrorIs(t, err, ErrNoOutcome, "no answer is a malformed one, never an absence")

	lc, from := newWorkerClientFrom(t, h, h.ServerHost)
	_, err = intactly(t, h, from, func() (*invoke.Resolution, error) {
		return lc.Lookup(t.Context(), fn("zoner"), invoke.Question{Name: "fail.", Type: "A"})
	})
	require.ErrorContains(t, err, "the resolver trapped")

	_, err = looked(t, c, fn("picker"), invoke.Question{Name: "geo.example.com.", Type: "A"})
	require.ErrorIs(t, err, ErrNoTarget)
	require.ErrorContains(t, err, `picker implements "proxy-router" rather than a dns resolver`)

	_, err = looked(t, c, fn("nope"), invoke.Question{})
	require.ErrorIs(t, err, specs.ErrNotFound)
}

// guarded is a worker answering admission beside its engine, as the worker service
// does: an instance is admitted unless it is "intruder", a request granted read
// unless its path is /private.
type guarded struct {
	*Service
	mu        sync.Mutex
	instances []string
}

func (g *guarded) AdmitInstance(_ context.Context, handle string, settings map[string]string, instance string) error {
	g.mu.Lock()
	g.instances = append(g.instances, handle+"/"+instance+"/"+settings["validator"])
	g.mu.Unlock()
	if instance == "intruder" {
		return errors.New("not admitted")
	}
	return nil
}

// admitted is every instance asked about since the first `since` asks.
func (g *guarded) admitted(since int) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.instances[since:])
}

// asked is how many instances have been asked about.
func (g *guarded) asked() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.instances)
}

func (g *guarded) AdmitRequest(_ context.Context, at Target, req *invoke.Request) (*invoke.Admission, error) {
	switch req.Path {
	case "/private":
		return &invoke.Admission{Denied: "not for " + at.Name}, nil
	case "/neither":
		return nil, nil
	}
	return &invoke.Admission{Granted: []string{"read:" + req.Headers["X-Who"][0]}}, nil
}

func TestAdmissionIsAnsweredOverTheWire(t *testing.T) {
	h, plain := worldsHarness(t)
	g := &guarded{Service: h.Worker}
	server := newHost(t, h.mn)
	serving, err := Serve(t.Context(), server, g)
	require.NoError(t, err)
	t.Cleanup(func() { serving.Close() })
	c, from := newWorkerClientFrom(t, h, server)

	// What crossed the wire is read off a pair of asks the network carried intact. A
	// faulted ask may not have arrived, or arrived twice, sent again.
	for {
		before, since := h.mn.Faulted(from.ID(), server.ID()), g.asked()
		admitted := c.AdmitInstance(t.Context(), "shop/prod/chat", map[string]string{"validator": "door"}, "room-42")
		require.Error(t, c.AdmitInstance(t.Context(), "shop/prod/chat", nil, "intruder"), "an intruder was admitted")
		if h.mn.Faulted(from.ID(), server.ID()) != before {
			continue
		}
		require.NoError(t, admitted)
		require.Equal(t, []string{"shop/prod/chat/room-42/door", "shop/prod/chat/intruder/"}, g.admitted(since), "the handle, settings and instance crossed the wire")
		break
	}

	out, err := rpctest.Again(t, func() (*invoke.Admission, error) {
		return c.AdmitRequest(t.Context(), fn("door"), &invoke.Request{Path: "/orders", Headers: map[string][]string{"X-Who": {"ada"}}})
	})
	require.NoError(t, err)
	require.Equal(t, &invoke.Admission{Granted: []string{"read:ada"}}, out)
	out, err = rpctest.Again(t, func() (*invoke.Admission, error) {
		return c.AdmitRequest(t.Context(), fn("door"), &invoke.Request{Path: "/private"})
	})
	require.NoError(t, err)
	require.Equal(t, &invoke.Admission{Denied: "not for door"}, out, "a denial is an answer, not an error")
	_, err = rpctest.Again(t, func() (*invoke.Admission, error) {
		return c.AdmitRequest(t.Context(), fn("door"), &invoke.Request{Path: "/neither"})
	})
	require.ErrorIs(t, err, ErrNoOutcome)

	// An engine on its own answers no admission.
	require.ErrorIs(t, rpctest.Sent(t, func() error {
		return plain.AdmitInstance(t.Context(), "shop/prod/chat", nil, "room-42")
	}), ErrNoAdmission)
	_, err = rpctest.Again(t, func() (*invoke.Admission, error) { return plain.AdmitRequest(t.Context(), fn("door"), nil) })
	require.ErrorIs(t, err, ErrNoAdmission)

	_, err = (&handler{s: g}).AdmitRequest(t.Context(), connect.NewRequest(&workerv1.AdmitRequestRequest{}))
	require.ErrorIs(t, err, ErrNoTarget)
}

// listed is a worker listing crons beside its engine, as the worker service does.
type listed struct {
	*Service
	crons []Schedule
	err   error
}

func (l listed) Crons(context.Context) ([]Schedule, error) { return l.crons, l.err }

func TestCronsCrossTheWireWithEveryField(t *testing.T) {
	h, plain := worldsHarness(t)
	every := Schedule{
		Handle: "shop/prod/QmNightly", ID: "QmNightly", Name: "nightly", Scope: []string{"billing"}, Path: "/billing/nightly",
		Spec: "0 3 * * *", Timezone: "Europe/Paris", OnOverlap: "skip", Jitter: 30 * time.Second,
		Fires: []worker.Callee{{
			Address: Target{Project: "shop", Environment: "prod", Scope: []string{"billing"}, Kind: "function", Name: "invoice"},
			Handle:  "shop/prod/QmInvoice",
		}},
		Starts:  []invoke.Grant{{Kind: "sync", Label: "steps", Handle: "shop/prod/QmSteps", Ops: []string{"start"}, Settings: map[string]string{"a": "b"}, Refused: "no"}},
		Refused: "one edge named nothing",
	}
	value := reflect.ValueOf(every)
	for i := range value.NumField() {
		require.False(t, value.Field(i).IsZero(), "the fixture leaves %s unset", value.Type().Field(i).Name)
	}

	for _, l := range []listed{{Service: h.Worker, crons: []Schedule{every}}, {Service: h.Worker, err: errors.New("manifests is out")}} {
		server := newHost(t, h.mn)
		serving, err := Serve(t.Context(), server, l)
		require.NoError(t, err)
		t.Cleanup(func() { serving.Close() })
		c, from := newWorkerClientFrom(t, h, server)

		if l.err == nil {
			got, err := rpctest.Again(t, func() ([]Schedule, error) { return c.Crons(t.Context()) })
			require.NoError(t, err)
			require.Equal(t, []Schedule{every}, got)
			continue
		}
		// The worker's failure is one to ask again, as a fault is, so it is read off a
		// listing the network carried intact.
		for {
			before := h.mn.Faulted(from.ID(), server.ID())
			_, err := c.Crons(t.Context())
			require.Error(t, err, "a worker that cannot list crons listed them")
			if h.mn.Faulted(from.ID(), server.ID()) == before {
				require.ErrorContains(t, err, "manifests is out")
				break
			}
		}
	}

	_, err := rpctest.Again(t, func() ([]Schedule, error) { return plain.Crons(t.Context()) })
	require.ErrorIs(t, err, ErrNoCrons, "an engine on its own lists no crons")
}

// serving is a worker serving its packages' files beside its engine, as the worker
// service does.
type serving struct {
	*Service
	err error
}

func (s serving) Files(_ context.Context, at Target, how site.Serving, method, path string) (*invoke.Response, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &invoke.Response{
		Status:  http.StatusOK,
		Headers: map[string][]string{"X-Package": {at.Kind + "/" + at.Name}},
		Body:    []byte(method + " " + path + " " + how.Mode + " " + how.Index + " " + how.NotFound),
	}, nil
}

func TestFilesCrossTheWireWithHowTheRouteServesThem(t *testing.T) {
	h, plain := worldsHarness(t)
	for _, s := range []serving{{Service: h.Worker}, {Service: h.Worker, err: fmt.Errorf("%w: package site", ErrNoArtifact)}} {
		server := newHost(t, h.mn)
		running, err := Serve(t.Context(), server, s)
		require.NoError(t, err)
		t.Cleanup(func() { running.Close() })
		c := newWorkerClientTo(t, h, server)

		at := worker.Callee{Address: specs.Address{Project: "shop", Environment: "prod", Scope: []string{"web"}, Kind: specs.KindPackage, Name: "site"}}
		got, err := rpctest.Again(t, func() (*invoke.Response, error) {
			return c.Files(t.Context(), at, site.Serving{Mode: site.ModeSPA, Index: "home.html", NotFound: "404.html"}, http.MethodGet, "/orders/42")
		})
		if s.err != nil {
			require.ErrorIs(t, err, ErrNoArtifact, "an unbuilt package is a deployment missing a piece, on every node")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, got.Status)
		require.Equal(t, []string{"package/site"}, got.Headers["X-Package"])
		require.Equal(t, "GET /orders/42 "+site.ModeSPA+" home.html 404.html", string(got.Body))
	}

	_, err := rpctest.Again(t, func() (*invoke.Response, error) {
		return plain.Files(t.Context(), worker.Callee{Address: specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindPackage, Name: "site"}}, site.Serving{}, http.MethodGet, "/")
	})
	require.ErrorIs(t, err, ErrNoFiles, "an engine on its own serves no files")

	handler := &handler{s: serving{Service: h.Worker}}
	_, err = handler.Files(t.Context(), connect.NewRequest(&workerv1.FilesRequest{}))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "a files call names its package")
}

func TestAWorldCallWithNoTargetIsRefused(t *testing.T) {
	h, _ := worldsHarness(t)
	handler := &handler{s: h.Worker}

	_, err := handler.Transform(t.Context(), connect.NewRequest(&workerv1.TransformRequest{}))
	require.ErrorIs(t, err, ErrNoTarget)
	_, err = handler.Route(t.Context(), connect.NewRequest(&workerv1.RouteRequest{}))
	require.ErrorIs(t, err, ErrNoTarget)
	_, err = handler.Direct(t.Context(), connect.NewRequest(&workerv1.DirectRequest{}))
	require.ErrorIs(t, err, ErrNoTarget)
	_, err = handler.Authorize(t.Context(), connect.NewRequest(&workerv1.AuthorizeRequest{}))
	require.ErrorIs(t, err, ErrNoTarget)
	_, err = handler.Lookup(t.Context(), connect.NewRequest(&workerv1.LookupRequest{}))
	require.ErrorIs(t, err, ErrNoTarget)
}

func TestANodeAdvertisesWhatItHolds(t *testing.T) {
	h := newHarness(t)
	require.Empty(t, h.Worker.Placements())
	require.Equal(t, 1.0, h.Worker.Room(), "a worker holding nothing has all its room")
	require.Zero(t, h.Worker.Handling())

	_, err := h.Worker.Resolve(t.Context(), specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindFunction, Name: "checkout"})
	require.NoError(t, err)

	require.Equal(t, []string{"shop/prod"}, h.Worker.Placements(), "placement names a deployment project/environment")
	require.Less(t, h.Worker.Room(), 1.0, "a project held is room taken")
}
