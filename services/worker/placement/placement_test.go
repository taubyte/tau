package placement

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement"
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

// recording is a local worker that answers, or does not.
type recording struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (r *recording) Invoke(context.Context, specs.Address, *invoke.Request) (*invoke.Response, error) {
	r.mu.Lock()
	r.calls++
	err := r.err
	r.mu.Unlock()

	if err != nil {
		return nil, err
	}
	return &invoke.Response{Status: 200, Body: []byte("served")}, nil
}

func (r *recording) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func at() specs.Address {
	return specs.Address{Project: "shop", Environment: "prod", Kind: "function", Name: "checkout"}
}

func newWorkers(t *testing.T, router Advisor, opts ...Option) (*Workers, host.Host) {
	t.Helper()

	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	h := newHost(t, mn)

	w, err := New(h, router, found(nil), opts...)
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	return w, h
}

func TestAWarmNodeIsPreferred(t *testing.T) {
	local := &recording{}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, WithLocal(local))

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
	local := &recording{}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, WithLocal(local))
	router.byName["worker"] = []row{{Peer: h.ID().String()}}

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.NoError(t, err)
	require.Equal(t, 1, local.count())
}

func TestANodeIsNotOfferedTwice(t *testing.T) {
	local := &recording{err: errors.New("no route to peer")}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, WithLocal(local))

	router.byName["worker/shop/prod"] = []row{{Peer: h.ID().String()}}
	router.byName["worker"] = []row{{Peer: h.ID().String()}}

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.Error(t, err)
	require.Equal(t, 1, local.count(), "the same node was tried twice")
}

func TestNothingReadyIsSaidPlainly(t *testing.T) {
	w, _ := newWorkers(t, &table{byName: map[string][]row{}})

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
		{"missing a secret", engine.ErrNoSecrets, false},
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
	local := &recording{err: errors.New("no route to peer")}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, WithLocal(local), WithAttempts(2))

	// The same peer listed several times: every one is a candidate, and the
	// budget is what stops the loop.
	me := h.ID().String()
	router.byName["worker"] = []row{{Peer: me}, {Peer: me}, {Peer: me}, {Peer: me}}

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.Error(t, err)
	require.Equal(t, 2, local.count())
}

func TestANonPeerCandidateIsSkipped(t *testing.T) {
	local := &recording{}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, WithLocal(local))
	router.byName["worker"] = []row{{Peer: "not-a-peer-id"}, {Peer: h.ID().String()}}

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.NoError(t, err)
	require.Equal(t, 1, local.count())
}

func TestANodeDoesNotFavourItself(t *testing.T) {
	local := &recording{}

	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, WithLocal(local))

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

	for _, opt := range []Option{WithLocal(nil), WithAttempts(0)} {
		_, err := New(h, &table{}, found(nil), opt)
		require.Error(t, err)
	}
}

func TestCloseIsIdempotentAndFinal(t *testing.T) {
	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router)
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

	first, err := w.invokerFor(other.ID().String())
	require.NoError(t, err)
	again, err := w.invokerFor(other.ID().String())
	require.NoError(t, err)
	require.Same(t, first, again)

	_, err = w.invokerFor("not a peer")
	require.ErrorContains(t, err, "is not a peer")

	require.NoError(t, w.Close())
	_, err = w.invokerFor(other.ID().String())
	require.ErrorIs(t, err, errClosed)
}

// This node is recognised however its id is spelt: one written another way still
// decodes to this node and is answered here.
func TestThisNodeIsAnsweredHereUnderAnyEncodingOfItsID(t *testing.T) {
	local := &recording{}
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	h := newHost(t, mn)
	w, err := New(h, &table{}, found(nil), WithLocal(local))
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })

	got, err := w.invokerFor(h.ID().String())
	require.NoError(t, err)
	require.Same(t, Invoker(local), got)

	asCID, err := w.invokerFor(libp2ppeer.ToCid(h.ID()).String())
	require.NoError(t, err)
	require.Same(t, Invoker(local), asCID)
}

// full is a local worker that offers every world a worker can serve, so what is
// tested below is the PLACEMENT of each verb rather than any one worker.
type full struct {
	recording
	conn net.Conn
}

func (f *full) Transform(context.Context, specs.Address, *invoke.Request) (*invoke.Outcome, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return &invoke.Outcome{Answer: &invoke.Response{Status: 204}}, nil
}

func (f *full) Route(context.Context, specs.Address, *invoke.Request) (*invoke.Routing, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return &invoke.Routing{None: "nowhere"}, nil
}

func (f *full) Direct(context.Context, specs.Address, *invoke.Connection, []byte) (*invoke.Direction, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return &invoke.Direction{Refused: "not this one"}, nil
}

func (f *full) Shape(context.Context, specs.Address, *invoke.Stream) (*invoke.Shaping, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return &invoke.Shaping{Pass: &invoke.Shaped{Out: []byte("shaped")}}, nil
}

func (f *full) AdmitInstance(context.Context, string, map[string]string, string) error {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return nil
}

func (f *full) AdmitRequest(context.Context, specs.Address, *invoke.Request) (*invoke.Admission, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return &invoke.Admission{Granted: []string{"read"}}, nil
}

func (f *full) Lookup(context.Context, specs.Address, invoke.Question) (*invoke.Resolution, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return &invoke.Resolution{Exists: true}, nil
}

func (f *full) Conn(context.Context, engine.Target, string) (net.Conn, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return f.conn, nil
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
		{"shape", func(w *Workers) error {
			out, err := w.Shape(t.Context(), at(), &invoke.Stream{Way: invoke.Inbound})
			if err == nil && string(out.Pass.Out) != "shaped" {
				return errors.New("not the proxy transformer's answer")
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
		{"lookup", func(w *Workers) error {
			out, err := w.Lookup(t.Context(), at(), invoke.Question{Name: "geo.example.com.", Type: "A"})
			if err == nil && !out.Exists {
				return errors.New("not the resolver's answer")
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := &full{}
			router := &table{byName: map[string][]row{}}
			w, h := newWorkers(t, router, WithLocal(local))
			router.byName["worker/shop/prod"] = []row{{Peer: h.ID().String()}}

			require.NoError(t, tc.call(w))
			require.Equal(t, 1, local.count())

			// THE WARM QUESTION FIRST, for every verb and not just Invoke.
			require.Equal(t, "shop/prod", router.questions()[0])
		})
	}
}

func TestAWorkerThatServesNoSuchWorldSaysSo(t *testing.T) {
	type testCase struct {
		name string
		call func(*Workers) error
		says string
	}
	for _, tc := range []testCase{
		{"transformer", func(w *Workers) error {
			_, err := w.Transform(t.Context(), at(), &invoke.Request{})
			return err
		}, "runs no transformer"},
		{"router", func(w *Workers) error {
			_, err := w.Route(t.Context(), at(), &invoke.Request{})
			return err
		}, "runs no router"},
		{"proxy router", func(w *Workers) error {
			_, err := w.Direct(t.Context(), at(), &invoke.Connection{}, nil)
			return err
		}, "runs no proxy router"},
		{"proxy transformer", func(w *Workers) error {
			_, err := w.Shape(t.Context(), at(), &invoke.Stream{})
			return err
		}, "runs no proxy transformer"},
		{"instance admission", func(w *Workers) error {
			return w.AdmitInstance(t.Context(), specs.Handle("shop", "prod", "chat"), nil, "room-42")
		}, "answers no admission"},
		{"request admission", func(w *Workers) error {
			_, err := w.AdmitRequest(t.Context(), at(), &invoke.Request{})
			return err
		}, "answers no admission"},
		{"dns resolver", func(w *Workers) error {
			_, err := w.Lookup(t.Context(), at(), invoke.Question{})
			return err
		}, "runs no dns resolver"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A bare Invoker: it answers requests and nothing else.
			local := &recording{}
			router := &table{byName: map[string][]row{}}
			w, h := newWorkers(t, router, WithLocal(local))
			router.byName["worker"] = []row{{Peer: h.ID().String()}}

			err := tc.call(w)
			require.ErrorContains(t, err, tc.says)
			require.Equal(t, 0, local.count())
		})
	}
}

func TestAConnectionToOurOwnWorkloadIsNotAStreamToOurselves(t *testing.T) {
	here, there := net.Pipe()
	t.Cleanup(func() { here.Close(); there.Close() })

	local := &full{conn: here}
	router := &table{byName: map[string][]row{}}
	w, h := newWorkers(t, router, WithLocal(local))
	router.byName["worker/shop/prod"] = []row{{Peer: h.ID().String()}}

	conn, err := w.Conn(t.Context(), at(), "http")
	require.NoError(t, err)
	require.Equal(t, here, conn)
	require.Equal(t, 1, local.count())
}

func TestAConnectionHasNowhereToGoWhenNoNodeIsReady(t *testing.T) {
	w, _ := newWorkers(t, &table{byName: map[string][]row{}})

	_, err := w.Conn(t.Context(), at(), "http")
	require.ErrorIs(t, err, ErrNoWorkers)
}

func TestAPeerThatIsNotOneIsNotTried(t *testing.T) {
	router := &table{byName: map[string][]row{
		"worker": {{Peer: "not-a-peer-id"}},
	}}
	w, _ := newWorkers(t, router, WithLocal(&full{}))

	_, err := w.Conn(t.Context(), at(), "http")
	require.ErrorContains(t, err, "is not a peer")
}

// Where placement cannot be asked, or advises nobody, a request goes to the workers
// discovery names.
func TestWithoutAdviceEveryDiscoveredWorkerIsTried(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	h := newHost(t, mn)
	local := &recording{}
	for _, advice := range []*table{{err: errors.New("placement is out")}, {byName: map[string][]row{}}} {
		w, err := New(h, advice, found{h.ID()}, WithLocal(local))
		require.NoError(t, err)
		t.Cleanup(func() { w.Close() })
		res, err := w.Invoke(t.Context(), at(), &invoke.Request{})
		require.NoError(t, err)
		require.Equal(t, 200, res.Status)
	}
	require.Equal(t, 2, local.count())

	w, err := New(h, &table{err: errors.New("placement is out")}, found(nil), WithLocal(local))
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	_, err = w.Invoke(t.Context(), at(), &invoke.Request{})
	require.NoError(t, err, "nobody discovered, and this node's own worker was not tried")
	require.Equal(t, 3, local.count())

	w, err = New(h, &table{err: errors.New("placement is out")}, found(nil))
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	_, err = w.Invoke(t.Context(), at(), &invoke.Request{})
	require.ErrorIs(t, err, ErrNoWorkers, "nobody to ask, nobody discovered, and no worker here")
}
