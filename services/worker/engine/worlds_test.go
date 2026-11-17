package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"

	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
)

// The four worlds a gateway and a proxy reach a worker through: transformer, router,
// proxy router, proxy transformer. Each arm crosses the wire, a malformed answer is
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

func (i *fakeInstance) Shape(_ context.Context, s *invoke.Stream) (*invoke.Shaping, error) {
	switch string(s.Chunk) {
	case "close":
		side := "inbound"
		if s.Way == invoke.Outbound {
			side = "outbound"
		}
		return &invoke.Shaping{Refused: "closed on the " + side + " side"}, nil
	case "neither":
		return &invoke.Shaping{}, nil
	case "fail":
		return nil, errors.New("the proxy transformer trapped")
	}
	return &invoke.Shaping{Pass: &invoke.Shaped{Out: append([]byte(s.Conn.ServerName+":"), s.Chunk...), State: append(s.State, '+')}}, nil
}

// worldsHarness is a worker over a project holding one function per world, and a
// handler to name where a world was wanted.
func worldsHarness(t *testing.T) (*harness, *Client) {
	t.Helper()
	fn := func(id, world, call string) string {
		return "id: " + id + "\npackage:\n    name: code\nimplements: " + world + "\nexecution:\n    call: " + call + "\n    timeout: 5s\n    memory: 16MB\n"
	}
	h := build(t, Config{}, resolvers()...)
	h.Manifests.State = publishedDocs(t, map[string]string{
		"/package/code.yaml":    "id: 7a1b7561-cb3d-8210-accc-7163dcf4c182\ntype: wasm\n",
		"/function/redact.yaml": fn("3a65f0e1-20b4-84dd-82a4-795e74d32712", "gateway-transformer", "transform"),
		"/function/edge.yaml":   fn("5f541f51-cda8-8b93-9cce-e66a827cf714", "gateway-router", "route"),
		"/function/picker.yaml": fn("0a53f767-efb6-870a-9d4a-0bf9a0580870", "proxy-router", "direct"),
		"/function/shaper.yaml": fn("b3f4e15e-0c1a-850f-b25e-1e86806bf07b", "proxy-transformer", "shape"),
		"/function/zoner.yaml":  fn("6b1c4a93-52de-8d07-b3f1-0e84a2c9d571", "dns-resolver", "resolve"),
		"/function/plain.yaml":  fn("27518372-19f1-8f30-ba73-69bb7e29fbb0", "handler", "handle"),
	})
	return h, newWorkerClient(t, h)
}

func fn(name string) specs.Address {
	return specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindFunction, Name: name}
}

func TestATransformerForwardsOrAnswersOverTheWire(t *testing.T) {
	_, c := worldsHarness(t)

	out, err := c.Transform(t.Context(), fn("redact"), &invoke.Request{
		Method: "POST", Path: "/orders", Headers: map[string][]string{"X-Trace": {"abc"}}, Body: []byte("order"),
	})
	require.NoError(t, err)
	require.Nil(t, out.Answer)
	require.Equal(t, &invoke.Request{Method: "POST", Path: "/orders/shaped", Headers: map[string][]string{"X-Trace": {"abc"}}, Body: []byte("order")}, out.Forward)

	out, err = c.Transform(t.Context(), fn("redact"), &invoke.Request{Method: "GET", Path: "/answer", Body: []byte("no")})
	require.NoError(t, err)
	require.Nil(t, out.Forward)
	require.Equal(t, 418, out.Answer.Status)
	require.Equal(t, []string{"GET"}, out.Answer.Headers["X-Seen"])
	require.Equal(t, []byte("no"), out.Answer.Body)

	_, err = c.Transform(t.Context(), fn("redact"), &invoke.Request{Path: "/neither"})
	require.ErrorIs(t, err, ErrNoOutcome, "neither arm is a malformed answer, not a default")

	_, err = c.Transform(t.Context(), fn("redact"), &invoke.Request{Path: "/fail"})
	require.ErrorContains(t, err, "the transformer trapped")

	_, err = c.Transform(t.Context(), fn("plain"), nil)
	require.ErrorIs(t, err, ErrNoTarget, "a handler named as a transformer is refused at the resolve")
	require.ErrorContains(t, err, `plain implements "handler" rather than a transformer`)

	_, err = c.Transform(t.Context(), fn("nope"), nil)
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

	_, err = c.Direct(t.Context(), fn("edge"), conn, nil)
	require.ErrorIs(t, err, ErrNoTarget)
	require.ErrorContains(t, err, `edge implements "gateway-router" rather than a proxy router`)

	_, err = c.Direct(t.Context(), fn("nope"), conn, nil)
	require.ErrorIs(t, err, specs.ErrNotFound)
}

func TestAProxyTransformerShapesOverTheWire(t *testing.T) {
	_, c := worldsHarness(t)
	conn := &invoke.Connection{ServerName: "db.example.com"}

	out, err := c.Shape(t.Context(), fn("shaper"), &invoke.Stream{Conn: conn, Way: invoke.Outbound, State: []byte("s"), Chunk: []byte("row")})
	require.NoError(t, err)
	require.Equal(t, &invoke.Shaping{Pass: &invoke.Shaped{Out: []byte("db.example.com:row"), State: []byte("s+")}}, out)

	out, err = c.Shape(t.Context(), fn("shaper"), &invoke.Stream{Conn: conn, Way: invoke.Outbound, Chunk: []byte("close")})
	require.NoError(t, err)
	require.Equal(t, &invoke.Shaping{Refused: "closed on the outbound side"}, out, "the direction crossed the wire")

	out, err = c.Shape(t.Context(), fn("shaper"), &invoke.Stream{Conn: conn, Chunk: []byte("close"), Last: true})
	require.NoError(t, err)
	require.Equal(t, &invoke.Shaping{Refused: "closed on the inbound side"}, out)

	_, err = c.Shape(t.Context(), fn("shaper"), nil)
	require.NoError(t, err, "an empty stream is the first chunk of nothing, not a panic")

	_, err = c.Shape(t.Context(), fn("shaper"), &invoke.Stream{Chunk: []byte("neither")})
	require.ErrorIs(t, err, ErrNoOutcome)

	_, err = c.Shape(t.Context(), fn("shaper"), &invoke.Stream{Chunk: []byte("fail")})
	require.ErrorContains(t, err, "the proxy transformer trapped")

	_, err = c.Shape(t.Context(), fn("picker"), nil)
	require.ErrorIs(t, err, ErrNoTarget)
	require.ErrorContains(t, err, `picker implements "proxy-router" rather than a proxy transformer`)

	_, err = c.Shape(t.Context(), fn("nope"), nil)
	require.ErrorIs(t, err, specs.ErrNotFound)
}

func TestADnsResolverAnswersOverTheWire(t *testing.T) {
	_, c := worldsHarness(t)

	out, err := c.Lookup(t.Context(), fn("zoner"), invoke.Question{Name: "geo.example.com.", Type: "A"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Resolution{Exists: true, Records: []string{"geo.example.com. 60 IN A 203.0.113.9", "asked wasm"}}, out,
		"the question crossed the wire and the spec's own tier answered it")

	out, err = c.Lookup(t.Context(), fn("zoner"), invoke.Question{Name: "absent.", Type: "A"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Resolution{}, out, "absent is an answer")

	out, err = c.Lookup(t.Context(), fn("zoner"), invoke.Question{Name: "empty.", Type: "MX"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Resolution{Exists: true}, out)

	_, err = c.Lookup(t.Context(), fn("zoner"), invoke.Question{Name: "neither.", Type: "A"})
	require.ErrorIs(t, err, ErrNoOutcome, "no answer is a malformed one, never an absence")

	_, err = c.Lookup(t.Context(), fn("zoner"), invoke.Question{Name: "fail.", Type: "A"})
	require.ErrorContains(t, err, "the resolver trapped")

	_, err = c.Lookup(t.Context(), fn("picker"), invoke.Question{Name: "geo.example.com.", Type: "A"})
	require.ErrorIs(t, err, ErrNoTarget)
	require.ErrorContains(t, err, `picker implements "proxy-router" rather than a dns resolver`)

	_, err = c.Lookup(t.Context(), fn("nope"), invoke.Question{})
	require.ErrorIs(t, err, specs.ErrNotFound)
}

// guarded is a worker answering admission beside its engine, as the worker service
// does: an instance is admitted unless it is "intruder", a request granted read
// unless its path is /private.
type guarded struct {
	*Service
	instances []string
}

func (g *guarded) AdmitInstance(_ context.Context, handle string, settings map[string]string, instance string) error {
	g.instances = append(g.instances, handle+"/"+instance+"/"+settings["validator"])
	if instance == "intruder" {
		return errors.New("not admitted")
	}
	return nil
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
	c, err := NewClient(h.CallerHost, server.ID())
	require.NoError(t, err)
	t.Cleanup(c.Close)

	require.NoError(t, c.AdmitInstance(t.Context(), "shop/prod/chat", map[string]string{"validator": "door"}, "room-42"))
	require.Error(t, c.AdmitInstance(t.Context(), "shop/prod/chat", nil, "intruder"))
	require.Equal(t, []string{"shop/prod/chat/room-42/door", "shop/prod/chat/intruder/"}, g.instances, "the handle, settings and instance crossed the wire")

	out, err := c.AdmitRequest(t.Context(), fn("door"), &invoke.Request{Path: "/orders", Headers: map[string][]string{"X-Who": {"ada"}}})
	require.NoError(t, err)
	require.Equal(t, &invoke.Admission{Granted: []string{"read:ada"}}, out)
	out, err = c.AdmitRequest(t.Context(), fn("door"), &invoke.Request{Path: "/private"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Admission{Denied: "not for door"}, out, "a denial is an answer, not an error")
	_, err = c.AdmitRequest(t.Context(), fn("door"), &invoke.Request{Path: "/neither"})
	require.ErrorIs(t, err, ErrNoOutcome)

	// An engine on its own answers no admission.
	require.ErrorIs(t, plain.AdmitInstance(t.Context(), "shop/prod/chat", nil, "room-42"), ErrNoAdmission)
	_, err = plain.AdmitRequest(t.Context(), fn("door"), nil)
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
		Fires:   []Target{{Project: "shop", Environment: "prod", Scope: []string{"billing"}, Kind: "function", Name: "invoice"}},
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
		c, err := NewClient(h.CallerHost, server.ID())
		require.NoError(t, err)
		t.Cleanup(c.Close)

		got, err := c.Crons(t.Context())
		if l.err != nil {
			require.ErrorContains(t, err, "manifests is out")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, []Schedule{every}, got)
	}

	_, err := plain.Crons(t.Context())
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
		c, err := NewClient(h.CallerHost, server.ID())
		require.NoError(t, err)
		t.Cleanup(c.Close)

		at := specs.Address{Project: "shop", Environment: "prod", Scope: []string{"web"}, Kind: specs.KindPackage, Name: "site"}
		got, err := c.Files(t.Context(), at, site.Serving{Mode: site.ModeSPA, Index: "home.html", NotFound: "404.html"}, http.MethodGet, "/orders/42")
		if s.err != nil {
			require.ErrorIs(t, err, ErrNoArtifact, "an unbuilt package is a deployment missing a piece, on every node")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, got.Status)
		require.Equal(t, []string{"package/site"}, got.Headers["X-Package"])
		require.Equal(t, "GET /orders/42 "+site.ModeSPA+" home.html 404.html", string(got.Body))
	}

	_, err := plain.Files(t.Context(), specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindPackage, Name: "site"}, site.Serving{}, http.MethodGet, "/")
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
	_, err = handler.Shape(t.Context(), connect.NewRequest(&workerv1.ShapeRequest{}))
	require.ErrorIs(t, err, ErrNoTarget)
	_, err = handler.Lookup(t.Context(), connect.NewRequest(&workerv1.LookupRequest{}))
	require.ErrorIs(t, err, ErrNoTarget)
}

func TestANodeAdvertisesWhatItHolds(t *testing.T) {
	h := newHarness(t)
	require.Empty(t, h.Worker.Proxies(t.Context()))
	require.Empty(t, h.Worker.Placements())
	require.Equal(t, 1.0, h.Worker.Room(), "a worker holding nothing has all its room")
	require.Zero(t, h.Worker.Handling())

	_, err := h.Worker.Resolve(t.Context(), specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindFunction, Name: "checkout"})
	require.NoError(t, err)

	require.Equal(t, []string{"shop/prod"}, h.Worker.Placements(), "placement names a deployment project/environment")
	require.Less(t, h.Worker.Room(), 1.0, "a project held is room taken")

	proxies := h.Worker.Proxies(t.Context())
	require.NotEmpty(t, proxies, "the fixture declares a proxy")
	for _, p := range proxies {
		require.Equal(t, "shop", p.Project)
		require.Equal(t, "prod", p.Environment)
		require.NotEmpty(t, p.Name)
	}
}
