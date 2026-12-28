package client_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	worker "github.com/taubyte/tau/services/worker/client"
)

// deciding is a worker on the wire whose every verb answers what it was set to, or
// fails with err, keeping the request it was last asked with.
type deciding struct {
	mu        sync.Mutex
	asked     *invoke.Request
	calls     int
	err       error
	outcome   *invoke.Outcome
	routing   *invoke.Routing
	direction *invoke.Direction
	verdict   *invoke.Verdict
	conn      net.Conn
}

var _ worker.Answers = (*deciding)(nil)

func (d *deciding) ask(req *invoke.Request) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	d.asked = req
	return d.err
}

func (d *deciding) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// opens makes conn the connection d opens next.
func (d *deciding) opens(conn net.Conn) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.conn = conn
}

func (d *deciding) request() *invoke.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.asked
}

func (d *deciding) Invoke(_ context.Context, _ worker.Target, req *invoke.Request) (*invoke.Response, error) {
	if err := d.ask(req); err != nil {
		return nil, err
	}
	return &invoke.Response{Status: 200}, nil
}

func (d *deciding) Transform(_ context.Context, _ worker.Target, req *invoke.Request) (*invoke.Outcome, error) {
	if err := d.ask(req); err != nil {
		return nil, err
	}
	return d.outcome, nil
}

func (d *deciding) Route(_ context.Context, _ worker.Target, req *invoke.Request) (*invoke.Routing, error) {
	if err := d.ask(req); err != nil {
		return nil, err
	}
	return d.routing, nil
}

func (d *deciding) Direct(context.Context, worker.Target, *invoke.Connection, []byte) (*invoke.Direction, error) {
	if err := d.ask(nil); err != nil {
		return nil, err
	}
	return d.direction, nil
}

func (d *deciding) Authorize(context.Context, worker.Target, *invoke.Connection) (*invoke.Verdict, error) {
	if err := d.ask(nil); err != nil {
		return nil, err
	}
	return d.verdict, nil
}

func (d *deciding) Lookup(context.Context, worker.Target, invoke.Question) (*invoke.Resolution, error) {
	if err := d.ask(nil); err != nil {
		return nil, err
	}
	return &invoke.Resolution{}, nil
}

func (d *deciding) Conn(context.Context, worker.Target, string) (net.Conn, error) {
	if err := d.ask(nil); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn, nil
}

// deciding is d reached as the one worker placement advises for at()'s deployment.
func (c *cloud) deciding(t *testing.T, d *deciding) *worker.Client {
	t.Helper()
	w, in := c.reaching(t, d)
	c.advise(in.ID())
	return w
}

// Every decision a workload can make comes back across the wire as it was made, each
// arm with what it carries.
func TestEveryDecisionCrossesTheWireAsItself(t *testing.T) {
	ctx := t.Context()
	headers := map[string][]string{"X-Seen": {"1", "2"}}

	forward := &invoke.Request{Method: "POST", Path: "/next", Headers: headers, Body: []byte("rewritten")}
	w := newCloud(t).deciding(t, &deciding{outcome: &invoke.Outcome{Forward: forward}})
	out, err := w.Transform(ctx, at(), &invoke.Request{})
	require.NoError(t, err)
	require.Nil(t, out.Answer)
	require.Equal(t, forward, out.Forward, "the request a transformer forwards is the one it rewrote")

	to := &invoke.Destination{Kind: "function", Namespace: "/billing", Name: "pay"}
	w = newCloud(t).deciding(t, &deciding{routing: &invoke.Routing{To: to}})
	routing, err := w.Route(ctx, at(), &invoke.Request{})
	require.NoError(t, err)
	require.Equal(t, &invoke.Routing{To: to}, routing)

	answer := &invoke.Response{Status: 302, Headers: map[string][]string{"Location": {"/elsewhere"}}, Body: []byte("moved")}
	w = newCloud(t).deciding(t, &deciding{routing: &invoke.Routing{Answer: answer}})
	routing, err = w.Route(ctx, at(), &invoke.Request{})
	require.NoError(t, err)
	require.Equal(t, &invoke.Routing{Answer: answer}, routing, "a router answering itself carries its whole answer")

	endpoint := &invoke.Endpoint{Kind: "service", Namespace: "/db", Name: "primary", Port: "postgres"}
	w = newCloud(t).deciding(t, &deciding{direction: &invoke.Direction{To: endpoint}})
	direction, err := w.Direct(ctx, at(), &invoke.Connection{Source: "10.0.0.1:1"}, []byte("PG"))
	require.NoError(t, err)
	require.Equal(t, &invoke.Direction{To: endpoint}, direction)

	w = newCloud(t).deciding(t, &deciding{direction: &invoke.Direction{More: 8}})
	direction, err = w.Direct(ctx, at(), &invoke.Connection{Source: "10.0.0.1:1"}, []byte("PG"))
	require.NoError(t, err)
	require.Equal(t, &invoke.Direction{More: 8}, direction, "a router asking to see more says how much")

	w = newCloud(t).deciding(t, &deciding{verdict: &invoke.Verdict{}})
	verdict, err := w.Authorize(ctx, at(), &invoke.Connection{Source: "10.0.0.1:1"})
	require.NoError(t, err)
	require.Equal(t, &invoke.Verdict{}, verdict, "an authorizer refusing nothing allows the connection")
}

// A workload deciding nothing is said as that, never taken for a decision.
func TestADecisionOfNeitherArmIsSaid(t *testing.T) {
	ctx := t.Context()
	w := newCloud(t).deciding(t, &deciding{outcome: &invoke.Outcome{}, routing: &invoke.Routing{}, direction: &invoke.Direction{}})

	_, err := w.Transform(ctx, at(), &invoke.Request{})
	require.ErrorIs(t, err, worker.ErrNoOutcome)
	_, err = w.Route(ctx, at(), &invoke.Request{})
	require.ErrorIs(t, err, worker.ErrNoOutcome)
	_, err = w.Direct(ctx, at(), &invoke.Connection{}, nil)
	require.ErrorIs(t, err, worker.ErrNoOutcome)
	_, err = w.Authorize(ctx, at(), &invoke.Connection{})
	require.ErrorIs(t, err, worker.ErrNoOutcome, "an authorizer answering no verdict was taken as allowing the connection")
}

// A caller with no request to send asks with an empty one, which is what the workload
// is handed.
func TestNoRequestIsAnEmptyOne(t *testing.T) {
	ctx := t.Context()
	d := &deciding{outcome: &invoke.Outcome{Answer: &invoke.Response{Status: 204}}, routing: &invoke.Routing{None: "nowhere"}}
	w := newCloud(t).deciding(t, d)
	empty := &invoke.Request{}

	res, err := w.Invoke(ctx, at(), nil)
	require.NoError(t, err)
	require.Equal(t, 200, res.Status)
	require.Equal(t, empty, d.request())

	out, err := w.Transform(ctx, at(), nil)
	require.NoError(t, err)
	require.Equal(t, 204, out.Answer.Status)
	require.Equal(t, empty, d.request())

	routing, err := w.Route(ctx, at(), nil)
	require.NoError(t, err)
	require.Equal(t, "nowhere", routing.None)
	require.Equal(t, empty, d.request())

	c := newCloud(t)
	guard, in := c.reaching(t, admitting{&answering{}})
	c.advise(in.ID())
	admission, err := guard.AdmitRequest(ctx, at(), nil)
	require.NoError(t, err)
	require.Equal(t, []string{"read"}, admission.Granted)
}

// A workload's refusal comes back as its sentinel from every verb, and no other worker
// is asked to decide again.
func TestARefusalComesBackAsItselfFromEveryVerb(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t)
	refusing, other := &deciding{err: worker.ErrNoRuntime}, &deciding{}
	_, in := c.reaching(t, refusing)
	c.advise(in.ID(), c.worker(t, other).ID())

	for {
		r, refused, asked := c.start(t, in), refusing.count(), other.count()
		w := r.w
		var errs [5]error
		_, errs[0] = w.Transform(ctx, at(), &invoke.Request{})
		_, errs[1] = w.Route(ctx, at(), &invoke.Request{})
		_, errs[2] = w.Direct(ctx, at(), &invoke.Connection{}, nil)
		_, errs[3] = w.Authorize(ctx, at(), &invoke.Connection{})
		_, errs[4] = w.Lookup(ctx, at(), invoke.Question{Name: "geo.example.com.", Type: "A"})
		require.LessOrEqual(t, refusing.count()+other.count(), refused+asked+len(errs), "a verb was decided twice")
		if !c.intact(r) {
			w.Close()
			continue
		}
		for i, verb := range []string{"transform", "route", "direct", "authorize", "lookup"} {
			require.ErrorIs(t, errs[i], worker.ErrNoRuntime, verb)
		}
		require.Equal(t, refused+len(errs), refusing.count())
		require.Equal(t, asked, other.count(), "a refusal was asked again of another worker")
		return
	}
}

// A worker that cannot reach the workload, or cannot be dialled, hands the connection
// to the next; the first to open it is the connection.
func TestAConnectionGoesOnFromAWorkerThatCannotReachTheWorkload(t *testing.T) {
	c := newCloud(t)
	cut, open := &deciding{err: errors.New("the port is not listening yet")}, &deciding{}
	_, in := c.reaching(t, cut)
	c.advise(absent(t), in.ID(), c.worker(t, open).ID())

	for {
		here, there := net.Pipe()
		t.Cleanup(func() { here.Close(); there.Close() })
		open.opens(there)

		r, cuts, opened := c.start(t, in), cut.count(), open.count()
		conn, err := r.w.Conn(t.Context(), at(), "http")
		if err == nil {
			t.Cleanup(func() { conn.Close() })
		}
		require.LessOrEqual(t, open.count(), opened+1, "the workload was opened twice")
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.NoError(t, err)
		go conn.Write([]byte("ping"))
		got := make([]byte, 4)
		_, err = io.ReadFull(here, got)
		require.NoError(t, err)
		require.Equal(t, "ping", string(got))
		require.Equal(t, cuts+1, cut.count())
		require.Equal(t, opened+1, open.count())
		return
	}
}

// No worker able to reach the workload is said once every one was asked, as the
// node's failure and not the workload's.
func TestNoWorkerReachingTheWorkloadIsSaid(t *testing.T) {
	c := newCloud(t)
	first, second := &deciding{err: errors.New("no route")}, &deciding{err: errors.New("no route")}
	_, in := c.reaching(t, first)
	c.advise(in.ID(), c.worker(t, second).ID())

	for {
		r, firsts, seconds := c.start(t, in), first.count(), second.count()
		_, err := r.w.Conn(t.Context(), at(), "http")
		require.Error(t, err, "no worker reaches the workload")
		require.LessOrEqual(t, second.count(), seconds+1)
		if !c.intact(r) {
			r.w.Close()
			continue
		}
		require.ErrorIs(t, err, worker.ErrUnreachableNode)
		require.ErrorIs(t, err, worker.ErrNoConnection)
		require.Equal(t, firsts+1, first.count())
		require.Equal(t, seconds+1, second.count())
		return
	}
}

// A worker refusing a connection to a workload that resolves nowhere says why, and
// does not call itself unable to reach it.
func TestAConnectionToNothingIsRefusedWithWhy(t *testing.T) {
	missing := &deciding{err: specs.ErrNotFound}
	w := newCloud(t).deciding(t, missing)

	_, err := w.Conn(t.Context(), at(), "http")
	require.ErrorIs(t, err, worker.ErrNoConnection)
	require.NotErrorIs(t, err, worker.ErrUnreachableNode)
	require.ErrorContains(t, err, specs.ErrNotFound.Error(), "the refusal names what the worker said")
	require.Equal(t, 1, missing.count())
}
