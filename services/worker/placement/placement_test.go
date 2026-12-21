package placement

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/worker/engine"
)

func newHost(t testing.TB, mn mocknet.Mocknet) host.Host {
	t.Helper()
	h, err := mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())
	return h
}

// row is one node a table holds: its peer, and how loaded it is.
type row struct {
	Peer string
	Load float64
}

// table is placement's advice over a fixed set of nodes, so what is tested is the
// choice and not a swarm: the nodes under <service>/<resource> hold it, the rest of
// those under <service> follow.
type table struct {
	mu     sync.Mutex
	byName map[string][]row
	asked  []string
	err    error
}

func (t *table) Advise(_ context.Context, service, resource string) ([]placements.Candidate, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.asked = append(t.asked, resource)
	if t.err != nil {
		return nil, t.err
	}
	var out []placements.Candidate
	held := map[string]bool{}
	for _, n := range t.byName[service+"/"+resource] {
		out = append(out, placements.Candidate{Peer: idOf(n.Peer), Holds: true})
		held[n.Peer] = true
	}
	for _, n := range t.byName[service] {
		if !held[n.Peer] {
			out = append(out, placements.Candidate{Peer: idOf(n.Peer)})
		}
	}
	return out, nil
}

// idOf is a peer's id, or a string that is not one carried as if it were.
func idOf(s string) libp2ppeer.ID {
	if id, err := libp2ppeer.Decode(s); err == nil {
		return id
	}
	return libp2ppeer.ID(s)
}

// found is the workers discovery names.
type found []libp2ppeer.ID

func (f found) Found() ([]libp2ppeer.ID, error) {
	if f == nil {
		return nil, errors.New("discovery names nobody")
	}
	return f, nil
}

func (t *table) questions() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.asked...)
}

// answering is a worker on the wire that answers every world its engine serves, or
// fails each ask with err, counting the asks.
type answering struct {
	mu    sync.Mutex
	calls int
	err   error
	conn  net.Conn
}

var _ engine.Answers = (*answering)(nil)

func (a *answering) asked() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	return a.err
}

func (a *answering) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func (a *answering) Invoke(context.Context, engine.Target, *invoke.Request) (*invoke.Response, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Response{Status: 200, Body: []byte("served")}, nil
}

func (a *answering) Transform(context.Context, engine.Target, *invoke.Request) (*invoke.Outcome, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Outcome{Answer: &invoke.Response{Status: 204}}, nil
}

func (a *answering) Route(context.Context, engine.Target, *invoke.Request) (*invoke.Routing, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Routing{None: "nowhere"}, nil
}

func (a *answering) Direct(context.Context, engine.Target, *invoke.Connection, []byte) (*invoke.Direction, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Direction{Refused: "not this one"}, nil
}

func (a *answering) Authorize(context.Context, engine.Target, *invoke.Connection) (*invoke.Verdict, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Verdict{Refused: "not admitted"}, nil
}

func (a *answering) Lookup(context.Context, engine.Target, invoke.Question) (*invoke.Resolution, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Resolution{Exists: true}, nil
}

func (a *answering) Conn(context.Context, engine.Target, string) (net.Conn, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return a.conn, nil
}

// admitting is a worker that answers admission too, as the worker service does.
type admitting struct{ *answering }

var _ engine.Admits = admitting{}

func (a admitting) AdmitInstance(context.Context, string, map[string]string, string) error {
	return a.asked()
}

func (a admitting) AdmitRequest(context.Context, engine.Target, *invoke.Request) (*invoke.Admission, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Admission{Granted: []string{"read"}}, nil
}

// Files answers a package route with the path it was asked for, served as the route
// said.
func (a admitting) Files(_ context.Context, _ engine.Target, serving site.Serving, _, path string) (*invoke.Response, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Response{Status: 200, Body: []byte(serving.Mode + path)}, nil
}

// serving serves a as h's worker, on its protocol.
func serving(t *testing.T, h host.Host, a engine.Answers) {
	t.Helper()
	s, err := engine.Serve(t.Context(), h, a)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
}

func at() specs.Address {
	return specs.Address{Project: "shop", Environment: "prod", Kind: "function", Name: "checkout"}
}

// newWorkers is the workers as a node reaches them on router's advice, the node
// itself running local, which it reaches as any other worker, through its protocol.
func newWorkers(t *testing.T, router Advisor, local engine.Answers, opts ...Option) (*Workers, host.Host) {
	t.Helper()

	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	h := rpc.Self(newHost(t, mn))
	if local != nil {
		serving(t, h, local)
	}

	w, err := New(h, router, found(nil), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	return w, h
}

func TestAWarmNodeIsPreferred(t *testing.T) {
	local := &answering{}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, local)

	router.byName["worker/shop/prod"] = []row{{Peer: h.ID().String(), Load: 0.9}}
	router.byName["worker"] = []row{{Peer: "somebody-else", Load: 0.1}}

	res, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.NoError(t, err)
	require.Equal(t, 200, res.Status)
	require.Equal(t, 1, local.count())

	// ONE QUESTION, about the deployment: placement answers the warm nodes first.
	require.Equal(t, []string{"shop/prod"}, router.questions())
}

func TestANodeThatHoldsNothingStillTakesIt(t *testing.T) {
	local := &answering{}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, local)
	router.byName["worker"] = []row{{Peer: h.ID().String()}}

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.NoError(t, err)
	require.Equal(t, 1, local.count())
}

func TestANodeIsNotOfferedTwice(t *testing.T) {
	local := &answering{err: errors.New("no route to peer")}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, local)

	router.byName["worker/shop/prod"] = []row{{Peer: h.ID().String()}}
	router.byName["worker"] = []row{{Peer: h.ID().String()}}

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.Error(t, err)
	require.Equal(t, 1, local.count(), "the same node was tried twice")
}

func TestNothingReadyIsSaidPlainly(t *testing.T) {
	w, _ := newWorkers(t, &table{byName: map[string][]row{}}, nil)

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.ErrorIs(t, err, ErrNoWorkers)
}

func TestOnlyAnUnreachableNodeIsRetried(t *testing.T) {
	type testCase struct {
		name    string
		err     error
		retried bool
	}
	for _, c := range []testCase{
		{"no route", errors.New("no route to peer"), true},
		{"stream reset", errors.New("stream reset"), true},

		{"the deployment is missing a tier", engine.ErrNoRuntime, false},
		{"missing an artifact", engine.ErrNoArtifact, false},
		{"a target that names nothing", engine.ErrNoTarget, false},
		{"the tier is not registered", invoke.ErrNoRuntime, false},
		{"the caller gave up", context.Canceled, false},
		{"the budget is spent", context.DeadlineExceeded, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.retried, unreachable(c.err))
		})
	}
}

func TestTheAttemptBudgetIsBounded(t *testing.T) {
	local := &answering{err: errors.New("no route to peer")}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, local, WithAttempts(2))

	// The same peer listed several times: every one is a candidate, and the
	// budget is what stops the loop.
	me := h.ID().String()
	router.byName["worker"] = []row{{Peer: me}, {Peer: me}, {Peer: me}, {Peer: me}}

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.Error(t, err)
	require.Equal(t, 2, local.count())
}

func TestANonPeerCandidateIsSkipped(t *testing.T) {
	local := &answering{}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, local)
	router.byName["worker"] = []row{{Peer: "not-a-peer-id"}, {Peer: h.ID().String()}}

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.NoError(t, err)
	require.Equal(t, 1, local.count())
}

func TestANodeDoesNotFavourItself(t *testing.T) {
	local := &answering{}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, local)

	// A less loaded peer that is not this one comes first, so this node is
	// never reached — and the call fails because that peer is not dialable
	// here, which is the proof it was tried.
	other := newHost(t, mocknet.New())
	router.byName["worker"] = []row{{Peer: other.ID().String(), Load: 0.1}, {Peer: h.ID().String(), Load: 0.9}}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	w.Invoke(ctx, at(), &invoke.Request{})
	require.Equal(t, 1, local.count(), "this node was reached only after the other one failed")
}

func TestWhatItRefuses(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	h := newHost(t, mn)

	_, err := New(nil, &table{}, found(nil))
	require.ErrorIs(t, err, ErrNoHost)

	_, err = New(h, nil, found(nil))
	require.ErrorIs(t, err, ErrNoAdvisor)
	_, err = New(h, &table{}, nil)
	require.ErrorIs(t, err, ErrNoAdvisor)

	_, err = New(h, &table{}, found(nil), WithAttempts(0))
	require.Error(t, err)
}

func TestCloseIsIdempotentAndFinal(t *testing.T) {
	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, &answering{})
	router.byName["worker"] = []row{{Peer: h.ID().String()}}

	require.NoError(t, w.Close())
	require.NoError(t, w.Close())

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.Error(t, err)
}

// A peer is asked over one client, kept and reused, and Close lets go of it: after
// it, nobody is reached, not even through a client already held.
func TestAPeersClientIsKeptAndCloseLetsGoOfIt(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	h, other := newHost(t, mn), newHost(t, mn)
	require.NoError(t, mn.LinkAll())
	w, err := New(h, &table{}, found(nil))
	require.NoError(t, err)

	first, err := w.clientFor(other.ID().String())
	require.NoError(t, err)
	again, err := w.clientFor(other.ID().String())
	require.NoError(t, err)
	require.Same(t, first, again)

	_, err = w.clientFor("not a peer")
	require.ErrorContains(t, err, "is not a peer")

	require.NoError(t, w.Close())
	_, err = w.clientFor(other.ID().String())
	require.ErrorIs(t, err, errClosed)
}

// This node is reached however its id is spelt: one written another way still
// decodes to this node and is answered here.
func TestThisNodeIsAnsweredHereUnderAnyEncodingOfItsID(t *testing.T) {
	local := &answering{}
	w, h := newWorkers(t, &table{}, local)

	for _, id := range []string{h.ID().String(), libp2ppeer.ToCid(h.ID()).String()} {
		c, err := w.clientFor(id)
		require.NoError(t, err)
		res, err := c.Invoke(t.Context(), at(), &invoke.Request{})
		require.NoError(t, err)
		require.Equal(t, 200, res.Status)
	}
	require.Equal(t, 2, local.count())
}

func TestEveryVerbIsPlacedTheSameWay(t *testing.T) {
	type testCase struct {
		name string
		call func(*Workers) error
	}
	for _, tc := range []testCase{
		{"transform", func(w *Workers) error {
			out, err := w.Transform(t.Context(), at(), &invoke.Request{})
			if err == nil && out.Answer.Status != 204 {
				return errors.New("not the transformer's answer")
			}
			return err
		}},
		{"route", func(w *Workers) error {
			out, err := w.Route(t.Context(), at(), &invoke.Request{})
			if err == nil && out.None != "nowhere" {
				return errors.New("not the router's answer")
			}
			return err
		}},
		{"direct", func(w *Workers) error {
			out, err := w.Direct(t.Context(), at(), &invoke.Connection{Source: "10.0.0.1:1"}, []byte("PG"))
			if err == nil && out.Refused != "not this one" {
				return errors.New("not the proxy router's answer")
			}
			return err
		}},
		{"authorize", func(w *Workers) error {
			out, err := w.Authorize(t.Context(), at(), &invoke.Connection{Source: "10.0.0.1:1"})
			if err == nil && out.Refused != "not admitted" {
				return errors.New("not the proxy authorizer's answer")
			}
			return err
		}},
		{"admit instance", func(w *Workers) error {
			return w.AdmitInstance(t.Context(), specs.Handle("shop", "prod", "chat"), nil, "room-42")
		}},
		{"admit request", func(w *Workers) error {
			out, err := w.AdmitRequest(t.Context(), at(), &invoke.Request{})
			if err == nil && len(out.Granted) != 1 {
				return errors.New("not the guard's answer")
			}
			return err
		}},
		{"files", func(w *Workers) error {
			out, err := w.Files(t.Context(), at(), site.Serving{Mode: site.ModeSPA}, "GET", "/a")
			if err == nil && string(out.Body) != site.ModeSPA+"/a" {
				return errors.New("not the package's file")
			}
			return err
		}},
		{"lookup", func(w *Workers) error {
			out, err := w.Lookup(t.Context(), at(), invoke.Question{Name: "geo.example.com.", Type: "A"})
			if err == nil && !out.Exists {
				return errors.New("not the resolver's answer")
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &answering{}
			router := &table{byName: map[string][]row{}}
			w, h := newWorkers(t, router, admitting{local})
			router.byName["worker/shop/prod"] = []row{{Peer: h.ID().String()}}

			require.NoError(t, tc.call(w))
			require.Equal(t, 1, local.count())

			// THE WARM QUESTION FIRST, for every verb and not just Invoke.
			require.Equal(t, "shop/prod", router.questions()[0])
		})
	}
}

// A worker whose engine answers no admission says so, and the ask moves on.
func TestAWorkerThatAnswersNoAdmissionSaysSo(t *testing.T) {
	local := &answering{}
	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, local)
	router.byName["worker"] = []row{{Peer: h.ID().String()}}

	require.ErrorIs(t, w.AdmitInstance(t.Context(), specs.Handle("shop", "prod", "chat"), nil, "room-42"), engine.ErrNoAdmission)
	_, err := w.AdmitRequest(t.Context(), at(), &invoke.Request{})
	require.ErrorIs(t, err, engine.ErrNoAdmission)
	_, err = w.Files(t.Context(), at(), site.Serving{}, "GET", "/a")
	require.ErrorIs(t, err, engine.ErrNoFiles, "a worker that serves no files says so")
	require.Equal(t, 0, local.count())
}

// A connection to this node's own workload goes through its protocol, which the
// transport carries in memory.
func TestAConnectionToOurOwnWorkloadIsCarriedByTheTransport(t *testing.T) {
	here, there := net.Pipe()
	t.Cleanup(func() { here.Close(); there.Close() })

	local := &answering{conn: there}
	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, local)
	router.byName["worker/shop/prod"] = []row{{Peer: h.ID().String()}}

	conn, err := w.Conn(t.Context(), at(), "http")
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	go conn.Write([]byte("ping"))
	got := make([]byte, 4)
	_, err = io.ReadFull(here, got)
	require.NoError(t, err)
	require.Equal(t, "ping", string(got))
	require.Equal(t, 1, local.count())
}

func TestAConnectionHasNowhereToGoWhenNoNodeIsReady(t *testing.T) {
	w, _ := newWorkers(t, &table{byName: map[string][]row{}}, nil)

	_, err := w.Conn(t.Context(), at(), "http")
	require.ErrorIs(t, err, ErrNoWorkers)
}

func TestAPeerThatIsNotOneIsNotTried(t *testing.T) {
	router := &table{byName: map[string][]row{
		"worker": {{Peer: "not-a-peer-id"}},
	}}
	w, _ := newWorkers(t, router, &answering{})

	_, err := w.Conn(t.Context(), at(), "http")
	require.ErrorContains(t, err, "is not a peer")
}

// Where placement cannot be asked, or advises nobody, a request goes to the workers
// discovery names.
func TestWithoutAdviceEveryDiscoveredWorkerIsTried(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	h := rpc.Self(newHost(t, mn))
	local := &answering{}
	serving(t, h, local)
	for _, advice := range []*table{{err: errors.New("placement is out")}, {byName: map[string][]row{}}} {
		w, err := New(h, advice, found{h.ID()})
		require.NoError(t, err)
		t.Cleanup(func() { w.Close() })
		res, err := w.Invoke(t.Context(), at(), &invoke.Request{})
		require.NoError(t, err)
		require.Equal(t, 200, res.Status)
	}
	require.Equal(t, 2, local.count())

	w, err := New(h, &table{err: errors.New("placement is out")}, found(nil))
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	_, err = w.Invoke(t.Context(), at(), &invoke.Request{})
	require.ErrorIs(t, err, ErrNoWorkers, "nobody to ask and nobody discovered")
	require.Equal(t, 2, local.count())
}
