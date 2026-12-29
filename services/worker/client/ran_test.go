package client_test

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	worker "github.com/taubyte/tau/services/worker/client"
)

// traps is a tier whose instances run every call they are handed and trap,
// counting the runs. A start that fails with start runs nothing; one that hangs
// serves until its deadline.
type traps struct {
	start error
	hangs bool
	runs  atomic.Int32
}

func (r *traps) Name() string { return "wasm" }

func (r *traps) Start(context.Context, invoke.Spec) (invoke.Instance, error) {
	if r.start != nil {
		return nil, r.start
	}
	return trapped{r}, nil
}

// trapped is an instance of traps.
type trapped struct{ tier *traps }

func (i trapped) trap() error {
	i.tier.runs.Add(1)
	return errors.New("wasm trap: unreachable")
}

func (i trapped) Serve(ctx context.Context, _ *invoke.Request) (*invoke.Response, error) {
	if i.tier.hangs {
		i.tier.runs.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, i.trap()
}

func (i trapped) Transform(context.Context, *invoke.Request) (*invoke.Outcome, error) {
	return nil, i.trap()
}

func (i trapped) Route(context.Context, *invoke.Request) (*invoke.Routing, error) {
	return nil, i.trap()
}

func (i trapped) Direct(context.Context, *invoke.Connection, []byte) (*invoke.Direction, error) {
	return nil, i.trap()
}

func (i trapped) Authorize(context.Context, *invoke.Connection) (*invoke.Verdict, error) {
	return nil, i.trap()
}

func (trapped) Close() error { return nil }

// pooled is a worker on the wire running every call in a pool of its own, as a
// worker's engine does once it has resolved the target.
type pooled struct{ pool *invoke.Pool }

var _ worker.Answers = pooled{}

func newPooled(t *testing.T, rt invoke.Runtime, opts ...invoke.Option) pooled {
	t.Helper()
	pool, err := invoke.NewPool(append([]invoke.Option{invoke.WithRuntime(rt)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	return pooled{pool}
}

// checkoutSpec is what a worker resolves at() to.
func checkoutSpec() invoke.Spec {
	return invoke.Spec{Runtime: "wasm", Name: "shop/prod/function/checkout", Revision: "r1"}
}

func (p pooled) Invoke(ctx context.Context, _ worker.Target, req *invoke.Request) (*invoke.Response, error) {
	return p.pool.Do(ctx, checkoutSpec(), req)
}

func (p pooled) Transform(ctx context.Context, _ worker.Target, req *invoke.Request) (*invoke.Outcome, error) {
	return p.pool.Transform(ctx, checkoutSpec(), req)
}

func (p pooled) Route(ctx context.Context, _ worker.Target, req *invoke.Request) (*invoke.Routing, error) {
	return p.pool.Route(ctx, checkoutSpec(), req)
}

func (p pooled) Direct(ctx context.Context, _ worker.Target, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	return p.pool.Direct(ctx, checkoutSpec(), conn, peeked)
}

func (p pooled) Authorize(ctx context.Context, _ worker.Target, conn *invoke.Connection) (*invoke.Verdict, error) {
	return p.pool.Authorize(ctx, checkoutSpec(), conn)
}

func (p pooled) Lookup(ctx context.Context, _ worker.Target, q invoke.Question) (*invoke.Resolution, error) {
	return p.pool.Resolve(ctx, checkoutSpec(), q)
}

func (p pooled) Conn(ctx context.Context, _ worker.Target, port string) (net.Conn, error) {
	return p.pool.Conn(ctx, checkoutSpec(), port)
}

// verb is one call a caller makes of the workers.
type verb struct {
	name string
	call func(context.Context, *worker.Client) error
}

// pooledVerbs are the calls a worker runs on a pooled instance.
func pooledVerbs() []verb {
	conn := &invoke.Connection{Source: "10.0.0.1:1"}
	return []verb{
		{"invoke", func(ctx context.Context, w *worker.Client) error {
			_, err := w.Invoke(ctx, at(), &invoke.Request{})
			return err
		}},
		{"transform", func(ctx context.Context, w *worker.Client) error {
			_, err := w.Transform(ctx, at(), &invoke.Request{})
			return err
		}},
		{"route", func(ctx context.Context, w *worker.Client) error {
			_, err := w.Route(ctx, at(), &invoke.Request{})
			return err
		}},
		{"direct", func(ctx context.Context, w *worker.Client) error {
			_, err := w.Direct(ctx, at(), conn, []byte("PG"))
			return err
		}},
		{"authorize", func(ctx context.Context, w *worker.Client) error {
			_, err := w.Authorize(ctx, at(), conn)
			return err
		}},
	}
}

// A WORKLOAD WHOSE GUEST TRAPPED RAN, and the trap is the answer: the next worker
// able to run it is not asked to run it again.
func TestAWorkloadThatTrappedIsNotRunAgainElsewhere(t *testing.T) {
	for _, v := range pooledVerbs() {
		t.Run(v.name, func(t *testing.T) {
			c := newCloud(t)
			first, next := &traps{}, &traps{}
			a := c.worker(t, newPooled(t, first))
			b := c.worker(t, newPooled(t, next))
			w, _ := c.reaching(t, nil)
			c.advise(a.ID(), b.ID())

			ranOnce(t, v.call(t.Context(), w), int(first.runs.Load()+next.runs.Load()))
		})
	}
}

// ranOnce checks what a call to a workload that fails as one that ran ends in, on
// any network: it ran on one worker and says so, unless its answer was lost on the
// way back; or no worker was reached and it ran nowhere. It never ran twice.
func ranOnce(t *testing.T, err error, runs int) {
	t.Helper()
	require.LessOrEqual(t, runs, 1, "a workload that ran was run again: %v", err)
	switch {
	case runs == 0:
		require.Error(t, err)
		require.NotErrorIs(t, err, invoke.ErrRan, "it ran nowhere")
	case !rpc.Lost(err):
		require.ErrorIs(t, err, invoke.ErrRan)
		require.ErrorContains(t, err, "wasm trap: unreachable")
	}
}

// A WORKLOAD THAT RAN PAST ITS TIMEOUT ran, and the caller hears its deadline: the
// next worker is not asked to run it again.
func TestAWorkloadThatRanPastItsTimeoutIsNotRunAgainElsewhere(t *testing.T) {
	c := newCloud(t)
	first, next := &traps{hangs: true}, &traps{hangs: true}
	a := c.worker(t, newPooled(t, first, invoke.WithTimeout(100*time.Millisecond)))
	b := c.worker(t, newPooled(t, next, invoke.WithTimeout(100*time.Millisecond)))
	w, _ := c.reaching(t, nil)
	c.advise(a.ID(), b.ID())

	_, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 1, first.runs.Load())
	require.Zero(t, next.runs.Load(), "a workload that ran was run again")
}

// A WORKLOAD THAT NEVER STARTED ran nothing, so the next worker takes it.
func TestAWorkloadThatNeverStartedIsTakenByTheNextWorker(t *testing.T) {
	c := newCloud(t)
	cold, next := &traps{start: errors.New("fetching the component: no provider")}, &answering{}
	a := c.worker(t, newPooled(t, cold))
	b := c.worker(t, next)
	w, _ := c.reaching(t, nil)
	c.advise(a.ID(), b.ID())

	res, err := w.Invoke(t.Context(), at(), &invoke.Request{})
	require.NoError(t, err)
	require.Equal(t, 200, res.Status)
	require.Zero(t, cold.runs.Load())
	require.Equal(t, 1, next.count())
}

// The verbs whose workload runs on an instance of its own say it ran as the pool
// does: a resolver asked a name, a validator asked about an instance, a guard asked
// about a request. Each is the answer.
func TestEveryVerbThatRanIsNotAskedAgainElsewhere(t *testing.T) {
	ran := invoke.Ran(errors.New("wasm trap: unreachable"))
	for _, v := range []verb{
		{"lookup", func(ctx context.Context, w *worker.Client) error {
			_, err := w.Lookup(ctx, at(), invoke.Question{Name: "geo.example.com.", Type: "A"})
			return err
		}},
		{"admit instance", func(ctx context.Context, w *worker.Client) error {
			return w.AdmitInstance(ctx, checkout, nil, "room-42")
		}},
		{"admit request", func(ctx context.Context, w *worker.Client) error {
			_, err := w.AdmitRequest(ctx, at(), &invoke.Request{})
			return err
		}},
	} {
		t.Run(v.name, func(t *testing.T) {
			c := newCloud(t)
			first, next := &answering{err: ran}, &answering{err: ran}
			a := c.worker(t, admitting{first})
			b := c.worker(t, admitting{next})
			w, _ := c.reaching(t, nil)
			c.advise(a.ID(), b.ID())

			ranOnce(t, v.call(t.Context(), w), first.count()+next.count())
		})
	}
}
