package client_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
	worker "github.com/taubyte/tau/services/worker/client"
	"github.com/taubyte/tau/services/worker/workertest"
)

// answering is a worker on the wire that answers every world its engine serves, or
// fails each ask with err, counting the asks.
type answering struct {
	mu    sync.Mutex
	calls int
	err   error
	conn  net.Conn
	crons []worker.Schedule
}

var (
	_ worker.Answers = (*answering)(nil)
	_ worker.Crons   = (*answering)(nil)
)

func (a *answering) asked() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	return a.err
}

func (a *answering) fail(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.err = err
}

func (a *answering) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func (a *answering) Invoke(context.Context, worker.Target, *invoke.Request) (*invoke.Response, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Response{Status: 200, Body: []byte("served")}, nil
}

func (a *answering) Transform(context.Context, worker.Target, *invoke.Request) (*invoke.Outcome, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Outcome{Answer: &invoke.Response{Status: 204}}, nil
}

func (a *answering) Route(context.Context, worker.Target, *invoke.Request) (*invoke.Routing, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Routing{None: "nowhere"}, nil
}

func (a *answering) Direct(context.Context, worker.Target, *invoke.Connection, []byte) (*invoke.Direction, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Direction{Refused: "not this one"}, nil
}

func (a *answering) Authorize(context.Context, worker.Target, *invoke.Connection) (*invoke.Verdict, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Verdict{Refused: "not admitted"}, nil
}

func (a *answering) Lookup(context.Context, worker.Target, invoke.Question) (*invoke.Resolution, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Resolution{Exists: true}, nil
}

func (a *answering) Conn(context.Context, worker.Target, string) (net.Conn, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return a.conn, nil
}

func (a *answering) Crons(context.Context) ([]worker.Schedule, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return a.crons, nil
}

// admitting is a worker that answers admission and serves files too, as the worker
// service does.
type admitting struct{ *answering }

var (
	_ worker.Admits = admitting{}
	_ worker.Files  = admitting{}
)

func (a admitting) AdmitInstance(context.Context, string, map[string]string, string) error {
	return a.asked()
}

func (a admitting) AdmitRequest(context.Context, worker.Target, *invoke.Request) (*invoke.Admission, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Admission{Granted: []string{"read"}}, nil
}

// Files answers a package route with the path it was asked for, served as the route
// said.
func (a admitting) Files(_ context.Context, _ worker.Target, serving site.Serving, _, path string) (*invoke.Response, error) {
	if err := a.asked(); err != nil {
		return nil, err
	}
	return &invoke.Response{Status: 200, Body: []byte(serving.Mode + path)}, nil
}

// at is a function as a caller that resolved nothing names it.
func at() worker.Callee {
	return worker.Callee{Address: specs.Address{Project: "shop", Environment: "prod", Kind: "function", Name: "checkout"}}
}

// resolved is at() as a caller that resolved it names it, by its handle.
func resolved() worker.Callee {
	c := at()
	c.Handle = checkout
	return c
}

// A callee named from a compiled project carries the handle of the resource it holds
// at the address, the one a worker reports an instance of; a resource it does not
// hold carries none.
func TestACalleeIsNamedByItsResourcesHandle(t *testing.T) {
	comp, err := schema.New(schema.WithLocal("../../../pkg/tcc/taubyte/v2/fixtures/basic"), schema.WithBranch("main"), schema.WithProject("shop"))
	require.NoError(t, err)
	obj, _, err := comp.Compile(t.Context())
	require.NoError(t, err)
	compiled, err := specs.Map(obj)
	require.NoError(t, err)
	p, err := specs.Of(compiled)
	require.NoError(t, err)

	fn := at().Address
	require.Equal(t, worker.Callee{Address: fn, Handle: checkout}, worker.CalleeOf(p, fn))

	missing := fn
	missing.Name = "nobody"
	require.Equal(t, worker.Callee{Address: missing}, worker.CalleeOf(p, missing))
}

// deployment is what placement is asked about for at().
const deployment = "shop/prod"

// checkout is the handle placement knows at()'s function by: the basic fixture's id
// for it.
var checkout = specs.Handle("shop", "prod", "b3c6aee6-e3c1-4dc9-9f9f-9eadb062307e")

// cloud is a network with placement on a node of its own.
type cloud struct {
	mn        *taupeer.Mocknet
	nodes     []*servicetest.Instance
	placement *placementtest.Placement
	// workers is how many of nodes run a worker.
	workers int
}

func newCloud(t *testing.T) *cloud {
	t.Helper()
	c := &cloud{mn: peertest.Net(t)}
	c.placement = placementtest.Serve(t, c.node(t))
	return c
}

// node is one more node, connected to every other.
func (c *cloud) node(t *testing.T) *servicetest.Instance {
	t.Helper()
	in := servicetest.New(t, c.mn, c.nodes...)
	c.nodes = append(c.nodes, in)
	return in
}

// faults is how many faults the network has made between in and every other node of
// the cloud. It only grows.
func (c *cloud) faults(in *servicetest.Instance) uint64 {
	var n uint64
	for _, o := range c.nodes {
		if o != in {
			n += c.mn.Faulted(in.ID(), o.ID())
		}
	}
	return n
}

// run is one call of a case, made by a client of its own so that what it asks
// placement is what it asks and not what an earlier client cached, with what the cloud
// had faulted and been asked before it.
type run struct {
	w      *asking
	in     *servicetest.Instance
	faults uint64
	asked  int
}

// start is a run from in, begun once in's discovery finds placement and every worker
// again. A fault before the run may leave a node doubted for a while after it, and a
// run that began without it would read as intact with no fault of its own.
func (c *cloud) start(t *testing.T, in *servicetest.Instance) run {
	t.Helper()
	require.Eventually(t, func() bool {
		return len(discovery.Find(in, worker.Protocol).Known()) == c.workers &&
			len(discovery.Find(in, placements.Protocol).Known()) == 1
	}, 10*time.Second, 10*time.Millisecond, "placement or a worker was never found again")
	w := askingFrom(t, in)
	return run{w: w, in: in, faults: c.faults(in), asked: len(c.placement.Asked())}
}

// askingFrom is the workers as a caller on in reaches them, asking placement first.
func askingFrom(t *testing.T, in *servicetest.Instance) *asking {
	t.Helper()
	w, err := worker.New(in.Node)
	require.NoError(t, err)
	a := &asking{Client: w, advice: placements.New(in.Node)}
	t.Cleanup(func() { a.Close() })
	return a
}

// intact is whether the network carried every stream between r's node and the rest of
// the cloud intact since r started. A case asserts exactly only what an intact run
// did, and runs again until one is.
func (c *cloud) intact(r run) bool { return c.faults(r.in) == r.faults }

// asked is what placement was asked since r started.
func (c *cloud) asked(r run) []string { return c.placement.Asked()[r.asked:] }

// worker is a node whose worker answers a.
func (c *cloud) worker(t *testing.T, a worker.Answers) *servicetest.Instance {
	t.Helper()
	in := c.node(t)
	workertest.Serve(t, in, a)
	c.workers++
	return in
}

// reaching is the workers as a gateway on a node of this cloud reaches them, that
// node's own worker answering local when there is one.
func (c *cloud) reaching(t *testing.T, local worker.Answers) (*asking, *servicetest.Instance) {
	t.Helper()
	in := c.node(t)
	if local != nil {
		workertest.Serve(t, in, local)
		c.workers++
	}
	finds(t, in, placements.Protocol)
	return askingFrom(t, in), in
}

// finds waits for in's discovery to find a node serving id.
func finds(t *testing.T, in *servicetest.Instance, id protocol.ID) {
	t.Helper()
	require.Eventually(t, func() bool { return len(discovery.Find(in, id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
}

// advise has placement advise peers, in order, for at()'s deployment.
func (c *cloud) advise(peers ...libp2ppeer.ID) {
	var a placements.Advice
	for i, p := range peers {
		a.Candidates = append(a.Candidates, placements.Candidate{Peer: p, Holds: i == 0})
	}
	c.placement.Set(service.Worker, deployment, a)
}

// absent is a peer nothing on the network is.
func absent(t *testing.T) libp2ppeer.ID { return elsewhere(t).ID() }

// elsewhere is a node on a network of its own.
func elsewhere(t *testing.T) taupeer.Node {
	n := peertest.Net(t).Mock(t.Context())
	t.Cleanup(n.Close)
	return n
}

func TestAWarmNodeIsPreferred(t *testing.T) {
	c := newCloud(t)
	local := &answering{}
	_, in := c.reaching(t, local)
	c.advise(in.ID(), absent(t))

	for {
		r, ran := c.start(t, in), local.count()
		res, err := r.w.Invoke(t.Context(), at(), &invoke.Request{})
		require.LessOrEqual(t, local.count(), ran+1, "the call ran twice")
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.NoError(t, err, "this node's own worker is reached")
		require.Equal(t, 200, res.Status)
		require.Equal(t, ran+1, local.count())

		// ONE QUESTION, about the deployment: placement answers the warm nodes first.
		require.Equal(t, []string{deployment}, c.asked(r))
		return
	}
}

// hot has placement advise, for at()'s function, the workers holding an instance of
// it and then others, as placement advises any resource.
func (c *cloud) hot(holding []libp2ppeer.ID, others ...libp2ppeer.ID) {
	var a placements.Advice
	for _, p := range holding {
		a.Candidates = append(a.Candidates, placements.Candidate{Peer: p, Holds: true})
	}
	for _, p := range others {
		a.Candidates = append(a.Candidates, placements.Candidate{Peer: p})
	}
	c.placement.Set(service.Worker, checkout, a)
}

// A WORKER WITH AN INSTANCE OF THE FUNCTION IS ASKED FIRST, ahead of the deployment's
// top holder, which would start one.
func TestAWorkerHoldingAnInstanceIsTriedFirst(t *testing.T) {
	c := newCloud(t)
	top, instance := &answering{}, &answering{}
	_, in := c.reaching(t, top)
	other := c.worker(t, instance)
	c.advise(in.ID(), other.ID())
	c.hot([]libp2ppeer.ID{other.ID()}, in.ID())

	for {
		r, tops, instances := c.start(t, in), top.count(), instance.count()
		_, err := r.w.Invoke(t.Context(), resolved(), &invoke.Request{})
		require.LessOrEqual(t, top.count()+instance.count(), tops+instances+1, "the call ran twice")
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.NoError(t, err)
		require.Equal(t, instances+1, instance.count(), "the worker holding an instance took it")
		require.Equal(t, tops, top.count())
		require.Equal(t, []string{checkout, deployment}, c.asked(r))
		return
	}
}

// A worker with an instance and no room hands the call on in the deployment's order,
// and is not asked again where that order names it too.
func TestAFullWorkerWithAnInstanceHandsTheCallToTheDeployment(t *testing.T) {
	c := newCloud(t)
	top, full := &answering{}, &answering{err: invoke.ErrAtCapacity}
	_, in := c.reaching(t, top)
	other := c.worker(t, full)
	c.advise(other.ID(), in.ID())
	c.hot([]libp2ppeer.ID{other.ID()})

	for {
		r, tops, fulls := c.start(t, in), top.count(), full.count()
		_, err := r.w.Invoke(t.Context(), resolved(), &invoke.Request{})
		require.LessOrEqual(t, top.count(), tops+1, "the call ran twice")
		require.LessOrEqual(t, full.count(), fulls+1, "the full worker was asked twice")
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.NoError(t, err, "this node's own worker is reached")
		require.Equal(t, tops+1, top.count())
		require.Equal(t, fulls+1, full.count(), "the full worker was asked once")
		return
	}
}

// Advice naming no worker with an instance leaves the deployment's order as it is.
func TestNoInstanceAnywhereLeavesTheDeploymentsOrder(t *testing.T) {
	c := newCloud(t)
	top, second := &answering{}, &answering{}
	_, in := c.reaching(t, top)
	other := c.worker(t, second)
	c.advise(in.ID(), other.ID())
	c.hot(nil, other.ID())

	for {
		r, tops, seconds := c.start(t, in), top.count(), second.count()
		_, err := r.w.Invoke(t.Context(), resolved(), &invoke.Request{})
		require.LessOrEqual(t, top.count()+second.count(), tops+seconds+1, "the call ran twice")
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tops+1, top.count())
		require.Equal(t, seconds, second.count())
		require.Equal(t, []string{checkout, deployment}, c.asked(r))
		return
	}
}

// Where placement advises nobody for the deployment, a worker it names as holding an
// instance is still asked, and a worker discovery finds that placement does not name
// is not.
func TestAWorkerWithAnInstanceIsAskedWithoutTheDeploymentsAdvice(t *testing.T) {
	c := newCloud(t)
	local, far := &answering{}, &answering{}
	c.worker(t, far)
	_, in := c.reaching(t, local)
	c.hot([]libp2ppeer.ID{in.ID()})

	for {
		r, locals := c.start(t, in), local.count()
		_, err := r.w.Invoke(t.Context(), resolved(), &invoke.Request{})
		require.LessOrEqual(t, local.count(), locals+1, "this node's own worker was asked twice in one call")
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.NoError(t, err)
		require.Equal(t, locals+1, local.count(), "the worker holding the instance took it")
		require.Zero(t, far.count(), "a worker placement did not name was asked")
		return
	}
}

// NOTHING PLACED IS SAID PLAINLY AND AT ONCE, for every verb, and no worker is asked,
// not this node's own nor one discovery finds. Every client on the node pauses a day
// before it asks again, so a call that answers at all paused nowhere.
func TestNothingPlacedIsSaidPlainlyAndAtOnce(t *testing.T) {
	c := newCloud(t)
	local, far := &answering{}, &answering{}
	c.worker(t, far)
	_, in := c.reaching(t, admitting{local})
	rpc.SetRetry(in.Node, rpc.Retry{First: 24 * time.Hour, Max: 24 * time.Hour, For: 24 * time.Hour})
	r := c.start(t, in)

	_, err := r.w.Invoke(t.Context(), resolved(), &invoke.Request{})
	require.ErrorIs(t, err, placements.ErrNonePlaced)
	_, err = r.w.Conn(t.Context(), at(), "http")
	require.ErrorIs(t, err, placements.ErrNonePlaced)
	_, err = r.w.AdmitRequest(t.Context(), at(), &invoke.Request{})
	require.ErrorIs(t, err, placements.ErrNonePlaced)
	require.ErrorIs(t, r.w.AdmitInstance(t.Context(), specs.Handle("shop", "prod", "chat"), nil, "room-42"), placements.ErrNonePlaced)
	require.Zero(t, local.count()+far.count(), "a worker placement did not name was asked")
}

// A PLACEMENT OUT OF REACH FAILS THE CALL, and no worker discovery finds is asked in
// its stead: one that cannot be found, and one that cannot answer.
func TestAPlacementOutOfReachFailsTheCallAndAsksNoWorker(t *testing.T) {
	mn := peertest.Net(t)
	far := &answering{}
	there := servicetest.New(t, mn)
	workertest.Serve(t, there, far)
	in := servicetest.New(t, mn, there)
	finds(t, in, worker.Protocol)
	once := askingFrom(t, in)
	once.once = true
	_, err := once.Invoke(t.Context(), resolved(), &invoke.Request{})
	require.ErrorIs(t, err, placements.ErrUnreachable)
	require.Zero(t, far.count(), "a worker discovery found was asked")

	c := newCloud(t)
	local, other := &answering{}, &answering{}
	w, _ := c.reaching(t, local)
	w.once = true
	c.worker(t, other)
	c.advise(c.nodes[len(c.nodes)-1].ID())
	c.placement.Fail(errors.New("placement is out"))
	_, err = w.Invoke(t.Context(), resolved(), &invoke.Request{})
	require.ErrorContains(t, err, "placement is out")
	require.Zero(t, local.count()+other.count(), "a worker discovery found was asked")
}

// A CALL HANDED NO WORKER FAILS AT ONCE: inside a bubble whose clock moves only when
// every goroutine in it waits, it answers before the clock has moved at all.
func TestACallHandedNoWorkerFailsAtOnce(t *testing.T) {
	n := elsewhere(t)
	synctest.Test(t, func(t *testing.T) {
		w, err := worker.New(n)
		require.NoError(t, err)
		start := time.Now()
		_, err = w.Invoke(t.Context(), worker.Placed{Address: at().Address}, &invoke.Request{})
		require.ErrorIs(t, err, worker.ErrNoneNamed)
		_, err = w.Conn(t.Context(), worker.Placed{Address: at().Address}, "http")
		require.ErrorIs(t, err, worker.ErrNoneNamed)
		require.Equal(t, start, time.Now(), "the call waited")
	})
}

// THE WORKERS NAMED ARE ASKED IN THE ORDER NAMED, each once, until one takes it.
func TestTheWorkersNamedAreAskedInOrder(t *testing.T) {
	c := newCloud(t)
	_, in := c.reaching(t, nil)
	first, second, third := &answering{err: invoke.ErrAtCapacity}, &answering{}, &answering{}
	order := []libp2ppeer.ID{c.worker(t, first).ID(), c.worker(t, second).ID(), c.worker(t, third).ID()}

	for {
		r, firsts, seconds := c.start(t, in), first.count(), second.count()
		_, err := r.w.Client.Invoke(t.Context(), worker.Placed{Address: at().Address, Workers: order}, &invoke.Request{})
		require.LessOrEqual(t, first.count()+second.count(), firsts+seconds+2)
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.NoError(t, err)
		require.Equal(t, firsts+1, first.count(), "the first named, full, was asked first")
		require.Equal(t, seconds+1, second.count(), "the second named took it")
		require.Zero(t, third.count(), "a worker after the one that took it was asked")
		return
	}
}

// A FULL WORKER RAN NOTHING, so the call goes on to the next candidate, however far
// down the advice the one with room is.
func TestAFullWorkerHandsTheCallToTheNext(t *testing.T) {
	c := newCloud(t)
	local := &answering{}
	_, in := c.reaching(t, local)
	full := make([]*answering, 4)
	advised := make([]libp2ppeer.ID, 0, len(full)+1)
	for i := range full {
		full[i] = &answering{err: invoke.ErrAtCapacity}
		advised = append(advised, c.worker(t, full[i]).ID())
	}
	c.advise(append(advised, in.ID())...)

	for {
		r, locals, fulls := c.start(t, in), local.count(), counts(full)
		_, err := r.w.Invoke(t.Context(), at(), &invoke.Request{})
		require.LessOrEqual(t, local.count(), locals+1, "this node's own worker was asked twice")
		for i, f := range full {
			require.LessOrEqual(t, f.count(), fulls[i]+1, "full worker %d was asked twice", i)
		}
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.NoError(t, err, "this node's own worker had room")
		require.Equal(t, locals+1, local.count(), "the one with room took it")
		for i, f := range full {
			require.Equal(t, fulls[i]+1, f.count(), "full worker %d was asked once", i)
		}
		return
	}
}

// counts is how many times each of workers has been asked.
func counts(workers []*answering) []int {
	n := make([]int, len(workers))
	for i, w := range workers {
		n[i] = w.count()
	}
	return n
}

// dropping is a worker that runs a call and loses its answer: its node drops the
// connection to the caller before it answers.
type dropping struct {
	answering
	node   taupeer.Node
	caller libp2ppeer.ID
}

func (d *dropping) Invoke(context.Context, worker.Target, *invoke.Request) (*invoke.Response, error) {
	d.asked()
	d.answering.mu.Lock()
	node, caller := d.node, d.caller
	d.answering.mu.Unlock()
	node.Host().Network().ClosePeer(caller)
	return &invoke.Response{Status: 200, Body: []byte("lost")}, nil
}

// A CALL THAT REACHED A WORKER AND LOST ITS ANSWER MAY HAVE RUN, so no other worker
// is asked: the caller hears that it failed, and the workload ran once.
func TestACallThatLostItsAnswerIsNotRunAgainElsewhere(t *testing.T) {
	c := newCloud(t)
	lost, next := &dropping{}, &answering{}
	first := c.worker(t, lost)
	other := c.worker(t, next)
	_, in := c.reaching(t, nil)
	lost.answering.mu.Lock()
	lost.node, lost.caller = first.Node, in.ID()
	lost.answering.mu.Unlock()
	c.advise(first.ID(), other.ID())

	for {
		r, losts, nexts := c.start(t, in), lost.count(), next.count()
		_, err := r.w.Invoke(t.Context(), at(), &invoke.Request{})
		require.LessOrEqual(t, lost.count()+next.count(), losts+nexts+1, "a call that may have run was run again")
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.Error(t, err)
		require.Equal(t, losts+1, lost.count())
		require.Equal(t, nexts, next.count(), "a call that may have run was run again")
		return
	}
}

// Conn opens the connection, then drops the caller before it hears so.
func (d *dropping) Conn(context.Context, worker.Target, string) (net.Conn, error) {
	d.asked()
	d.answering.mu.Lock()
	node, caller, conn := d.node, d.caller, d.conn
	d.answering.mu.Unlock()
	node.Host().Network().ClosePeer(caller)
	return conn, nil
}

// undecided is a transformer that runs and decides neither to answer nor to forward.
type undecided struct{ *answering }

func (u undecided) Transform(context.Context, worker.Target, *invoke.Request) (*invoke.Outcome, error) {
	u.asked()
	return &invoke.Outcome{}, nil
}

// A WORKER THAT ANSWERED IS THE ANSWER, whatever it answered: a target its
// deployment does not hold is not there on any node, and a transformer that ran and
// decided nothing would run again.
func TestAWorkerThatAnsweredIsNotAskedAgainElsewhere(t *testing.T) {
	type testCase struct {
		name    string
		answers func(*answering) worker.Answers
		call    func(*asking) error
		want    error
	}
	for _, tc := range []testCase{
		{"a target not there", func(a *answering) worker.Answers { a.fail(specs.ErrNotFound); return a },
			func(w *asking) error {
				_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
				return err
			}, specs.ErrNotFound},
		{"a transformer that decided nothing", func(a *answering) worker.Answers { return undecided{a} },
			func(w *asking) error {
				_, err := w.Transform(t.Context(), at(), &invoke.Request{})
				return err
			}, worker.ErrNoOutcome},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCloud(t)
			answered, next := &answering{}, &answering{}
			first := c.worker(t, tc.answers(answered))
			other := c.worker(t, next)
			w, _ := c.reaching(t, nil)
			c.advise(first.ID(), other.ID())

			require.ErrorIs(t, tc.call(w), tc.want)
			require.Equal(t, 1, answered.count())
			require.Zero(t, next.count(), "a worker that answered was passed over")
		})
	}
}

// A CONNECTION A WORKER REFUSED, saying no other node would do better, is refused:
// the next worker is not asked to open it.
func TestAConnectionAWorkerRefusedIsNotOpenedElsewhere(t *testing.T) {
	here, there := net.Pipe()
	t.Cleanup(func() { here.Close(); there.Close() })
	c := newCloud(t)
	refuses, next := &answering{err: specs.ErrNotFound}, &answering{conn: there}
	first := c.worker(t, refuses)
	other := c.worker(t, next)
	w, _ := c.reaching(t, nil)
	c.advise(first.ID(), other.ID())

	_, err := w.Conn(t.Context(), at(), "http")
	require.ErrorIs(t, err, worker.ErrNoConnection)
	require.NotErrorIs(t, err, worker.ErrUnreachableNode)
	require.Equal(t, 1, refuses.count())
	require.Zero(t, next.count(), "a refused connection was opened on another worker")
}

// A CONNECTION THAT REACHED A WORKER AND LOST ITS ANSWER may have been opened there,
// so no other worker opens it again.
func TestAConnectionThatLostItsAnswerIsNotOpenedElsewhere(t *testing.T) {
	var pipes [4]net.Conn
	pipes[0], pipes[1] = net.Pipe()
	pipes[2], pipes[3] = net.Pipe()
	t.Cleanup(func() {
		for _, p := range pipes {
			p.Close()
		}
	})
	c := newCloud(t)
	lost, next := &dropping{answering: answering{conn: pipes[1]}}, &answering{conn: pipes[3]}
	first := c.worker(t, lost)
	other := c.worker(t, next)
	_, in := c.reaching(t, nil)
	lost.answering.mu.Lock()
	lost.node, lost.caller = first.Node, in.ID()
	lost.answering.mu.Unlock()
	c.advise(first.ID(), other.ID())

	for {
		r, losts, nexts := c.start(t, in), lost.count(), next.count()
		conn, err := r.w.Conn(t.Context(), at(), "http")
		if err == nil {
			conn.Close()
		}
		require.LessOrEqual(t, lost.count()+next.count(), losts+nexts+1, "a connection that may have been opened was opened again")
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.Error(t, err)
		require.Equal(t, losts+1, lost.count())
		require.Equal(t, nexts, next.count(), "a connection that may have been opened was opened again")
		return
	}
}

// A CONNECTION GOES ON past a worker that could not reach the workload or had no
// room, and past a node never reached: one that could not be dialled, one that
// serves no worker, and one listed as serving a worker that refuses it once the Open
// is sent. None of them opened anything.
func TestAConnectionGoesOnPastAWorkerThatOpenedNothing(t *testing.T) {
	here, there := net.Pipe()
	t.Cleanup(func() { here.Close(); there.Close() })
	c := newCloud(t)
	full, next := &answering{err: invoke.ErrAtCapacity}, &answering{conn: there}
	first := c.worker(t, full)
	plain, listed := c.node(t), c.node(t)
	other := c.worker(t, next)
	w, in := c.reaching(t, nil)
	peers := in.Host().Peerstore()
	require.Eventually(t, func() bool {
		known, err := peers.GetProtocols(listed.ID())
		return err == nil && len(known) > 0
	}, 10*time.Second, 10*time.Millisecond, "the caller never identified the node")
	require.NoError(t, peers.AddProtocols(listed.ID(), worker.StreamProtocol))
	c.advise(absent(t), plain.ID(), listed.ID(), first.ID(), other.ID())

	faults := c.faults(in)
	conn, err := w.Conn(t.Context(), at(), "http")
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	require.Equal(t, 1, next.count())
	require.LessOrEqual(t, full.count(), 1, "the full worker was asked twice")
	if c.faults(in) == faults {
		require.Equal(t, 1, full.count(), "the full worker, reachable, was asked")
	}
}

// EVERY CANDIDATE IS ASKED before the caller hears that none had room.
func TestNoRoomAnywhereIsSaidOnceEveryWorkerWasAsked(t *testing.T) {
	c := newCloud(t)
	_, in := c.reaching(t, nil)
	full := make([]*answering, 5)
	advised := make([]libp2ppeer.ID, 0, len(full))
	for i := range full {
		full[i] = &answering{err: invoke.ErrAtCapacity}
		advised = append(advised, c.worker(t, full[i]).ID())
	}
	c.advise(advised...)

	for {
		r, asked := c.start(t, in), counts(full)
		_, err := r.w.Invoke(t.Context(), at(), &invoke.Request{})
		require.Error(t, err, "no worker had room")
		for i, f := range full {
			require.LessOrEqual(t, f.count(), asked[i]+1, "worker %d was asked twice", i)
		}
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.ErrorIs(t, err, invoke.ErrAtCapacity)
		for i, f := range full {
			require.Equal(t, asked[i]+1, f.count(), "worker %d was asked", i)
		}
		r.w.Close()
		break
	}

	for {
		r, asked := c.start(t, in), counts(full)
		_, err := r.w.Conn(t.Context(), at(), "http")
		require.Error(t, err, "no worker had room for a connection")
		for i, f := range full {
			require.LessOrEqual(t, f.count(), asked[i]+1, "worker %d was asked twice for the connection", i)
		}
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.ErrorIs(t, err, invoke.ErrAtCapacity, "a connection no worker had room for says so too")
		for i, f := range full {
			require.Equal(t, asked[i]+1, f.count(), "worker %d was asked for the connection", i)
		}
		return
	}
}

// A node that answered is the answer: the next candidate is not asked to run the
// workload again.
func TestANodeThatAnsweredIsTheAnswer(t *testing.T) {
	c := newCloud(t)
	first := &answering{err: worker.ErrNoRuntime}
	second := &answering{}
	_, in := c.reaching(t, first)
	other := c.worker(t, second)
	c.advise(in.ID(), other.ID())

	for {
		r, firsts, seconds := c.start(t, in), first.count(), second.count()
		_, err := r.w.Invoke(t.Context(), at(), &invoke.Request{})
		require.LessOrEqual(t, first.count()+second.count(), firsts+seconds+1, "the next candidate was asked after one answered")
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.ErrorIs(t, err, worker.ErrNoRuntime)
		require.Equal(t, firsts+1, first.count())
		require.Equal(t, seconds, second.count())
		return
	}
}

// A CALL NO WORKER TOOK SAYS WHY EACH DID NOT, so a worker that could not be reached
// is seen as one to ask again, however full the last one asked was.
func TestACallNoWorkerTookSaysWhyEachDidNot(t *testing.T) {
	c := newCloud(t)
	w, in := c.reaching(t, nil)
	full := &answering{err: invoke.ErrAtCapacity}
	c.advise(absent(t), c.worker(t, full).ID())

	for {
		before, asked := c.faults(in), full.count()
		_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
		require.Error(t, err, "no worker had room")
		if c.faults(in) != before {
			continue
		}
		require.ErrorIs(t, err, invoke.ErrAtCapacity)
		require.True(t, rpc.Unreached(err), "the worker that could not be reached was hidden behind the full one")
		require.Equal(t, asked+1, full.count())
		return
	}
}

func TestWhatItRefuses(t *testing.T) {
	_, err := worker.New(nil)
	require.ErrorIs(t, err, worker.ErrNoHost)
}

func TestCloseIsIdempotentAndFinal(t *testing.T) {
	c := newCloud(t)
	w, in := c.reaching(t, &answering{})
	c.advise(in.ID())

	require.NoError(t, w.Close())
	require.NoError(t, w.Close())

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.Error(t, err)
}

func TestEveryVerbIsPlacedTheSameWay(t *testing.T) {
	type testCase struct {
		name string
		call func(*asking) error
	}
	for _, tc := range []testCase{
		{"transform", func(w *asking) error {
			out, err := w.Transform(t.Context(), at(), &invoke.Request{})
			if err == nil && out.Answer.Status != 204 {
				return errors.New("not the transformer's answer")
			}
			return err
		}},
		{"route", func(w *asking) error {
			out, err := w.Route(t.Context(), at(), &invoke.Request{})
			if err == nil && out.None != "nowhere" {
				return errors.New("not the router's answer")
			}
			return err
		}},
		{"direct", func(w *asking) error {
			out, err := w.Direct(t.Context(), at(), &invoke.Connection{Source: "10.0.0.1:1"}, []byte("PG"))
			if err == nil && out.Refused != "not this one" {
				return errors.New("not the proxy router's answer")
			}
			return err
		}},
		{"authorize", func(w *asking) error {
			out, err := w.Authorize(t.Context(), at(), &invoke.Connection{Source: "10.0.0.1:1"})
			if err == nil && out.Refused != "not admitted" {
				return errors.New("not the proxy authorizer's answer")
			}
			return err
		}},
		{"admit instance", func(w *asking) error {
			return w.AdmitInstance(t.Context(), specs.Handle("shop", "prod", "chat"), nil, "room-42")
		}},
		{"admit request", func(w *asking) error {
			out, err := w.AdmitRequest(t.Context(), at(), &invoke.Request{})
			if err == nil && len(out.Granted) != 1 {
				return errors.New("not the guard's answer")
			}
			return err
		}},
		{"files", func(w *asking) error {
			out, err := w.Files(t.Context(), at(), site.Serving{Mode: site.ModeSPA}, "GET", "/a")
			if err == nil && string(out.Body) != site.ModeSPA+"/a" {
				return errors.New("not the package's file")
			}
			return err
		}},
		{"lookup", func(w *asking) error {
			out, err := w.Lookup(t.Context(), at(), invoke.Question{Name: "geo.example.com.", Type: "A"})
			if err == nil && !out.Exists {
				return errors.New("not the resolver's answer")
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCloud(t)
			local := &answering{}
			_, in := c.reaching(t, admitting{local})
			c.advise(in.ID())

			for {
				r, ran := c.start(t, in), local.count()
				err := tc.call(r.w)
				if !c.intact(r) {
					r.w.Close()
					continue
				}
				require.NoError(t, err, "this node's own worker is reached")
				require.Equal(t, ran+1, local.count())

				// THE WARM QUESTION FIRST, for every verb and not just Invoke.
				asked := c.asked(r)
				require.NotEmpty(t, asked)
				require.Equal(t, deployment, asked[0])
				return
			}
		})
	}
}

// A worker whose engine answers no admission says so, and the ask moves on.
func TestAWorkerThatAnswersNoAdmissionSaysSo(t *testing.T) {
	c := newCloud(t)
	local := &answering{}
	w, in := c.reaching(t, local)
	c.advise(in.ID())

	require.ErrorIs(t, w.AdmitInstance(t.Context(), specs.Handle("shop", "prod", "chat"), nil, "room-42"), worker.ErrNoAdmission)
	_, err := w.AdmitRequest(t.Context(), at(), &invoke.Request{})
	require.ErrorIs(t, err, worker.ErrNoAdmission)
	_, err = w.Files(t.Context(), at(), site.Serving{}, "GET", "/a")
	require.ErrorIs(t, err, worker.ErrNoFiles, "a worker that serves no files says so")
	require.Equal(t, 0, local.count())
}

// A connection to this node's own workload goes through its protocol, which the
// transport carries in memory.
func TestAConnectionToOurOwnWorkloadIsCarriedByTheTransport(t *testing.T) {
	here, there := net.Pipe()
	t.Cleanup(func() { here.Close(); there.Close() })

	c := newCloud(t)
	local := &answering{conn: there}
	w, in := c.reaching(t, local)
	c.advise(in.ID())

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

// The crons are listed by the first worker that answers, one that cannot answer
// passed over.
func TestCronsAreListedByAWorkerThatAnswers(t *testing.T) {
	c := newCloud(t)
	nightly := worker.Schedule{Handle: "shop/prod/nightly", Spec: "0 3 * * *", Fires: []worker.Callee{resolved()}}
	local := &answering{crons: []worker.Schedule{nightly}}
	w, _ := c.reaching(t, local)

	got, err := w.Crons(t.Context())
	require.NoError(t, err)
	require.Equal(t, []worker.Schedule{nightly}, got)

	local.fail(errors.New("manifests is out"))
	_, err = w.Crons(t.Context())
	require.ErrorContains(t, err, "manifests is out")

	nobody, _ := newCloud(t).reaching(t, nil)
	_, err = nobody.Crons(t.Context())
	require.Error(t, err, "no worker to ask")
}
