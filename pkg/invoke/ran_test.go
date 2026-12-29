package invoke

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// faulting is an instance whose every call fails with err, counting the calls it was
// handed.
type faulting struct {
	err   error
	calls atomic.Int32
}

func (f *faulting) fail() error {
	f.calls.Add(1)
	return f.err
}

func (f *faulting) Serve(context.Context, *Request) (*Response, error) { return nil, f.fail() }

func (f *faulting) Transform(context.Context, *Request) (*Outcome, error) { return nil, f.fail() }

func (f *faulting) Route(context.Context, *Request) (*Routing, error) { return nil, f.fail() }

func (f *faulting) Direct(context.Context, *Connection, []byte) (*Direction, error) {
	return nil, f.fail()
}

func (f *faulting) Authorize(context.Context, *Connection) (*Verdict, error) { return nil, f.fail() }

func (f *faulting) Close() error { return nil }

// pooledCall is one of the calls the pool hands an instance.
type pooledCall struct {
	name string
	call func(context.Context, *Pool, Spec) error
}

func pooledCalls() []pooledCall {
	return []pooledCall{
		{"serve", func(ctx context.Context, p *Pool, s Spec) error {
			_, err := p.Do(ctx, s, &Request{})
			return err
		}},
		{"transform", func(ctx context.Context, p *Pool, s Spec) error {
			_, err := p.Transform(ctx, s, &Request{})
			return err
		}},
		{"route", func(ctx context.Context, p *Pool, s Spec) error {
			_, err := p.Route(ctx, s, &Request{})
			return err
		}},
		{"direct", func(ctx context.Context, p *Pool, s Spec) error {
			_, err := p.Direct(ctx, s, conn(), nil)
			return err
		}},
		{"authorize", func(ctx context.Context, p *Pool, s Spec) error {
			_, err := p.Authorize(ctx, s, conn())
			return err
		}},
	}
}

// A REQUEST AN INSTANCE WAS HANDED AND FAILED is one that ran, whichever call
// carried it: a trap keeps its own error beneath. An instance refusing it before
// running any of it says so, and that is not one that ran.
func TestAFailureOfARequestAnInstanceWasHandedIsOneThatRan(t *testing.T) {
	trap := errors.New("wasm trap: unreachable")
	for _, c := range pooledCalls() {
		t.Run(c.name, func(t *testing.T) {
			inst := &faulting{err: trap}
			p, _ := newPool(t, steers{inst: inst}, nil)
			err := c.call(t.Context(), p, spec("shop", "r1"))
			require.ErrorIs(t, err, ErrRan)
			require.ErrorIs(t, err, trap)
			require.EqualValues(t, 1, inst.calls.Load())

			refusing := &faulting{err: fmt.Errorf("%w: shop is closed", ErrNotServable)}
			p, _ = newPool(t, steers{inst: refusing}, nil)
			err = c.call(t.Context(), p, spec("shop", "r1"))
			require.ErrorIs(t, err, ErrNotServable)
			require.NotErrorIs(t, err, ErrRan)
		})
	}
}

// What fails before an instance is handed the request ran nothing: a start that
// failed, a tier that is not registered, one that cannot serve the call, no room.
func TestAFailureBeforeAnInstanceIsHandedTheRequestRanNothing(t *testing.T) {
	failing := newFakeRuntime("fake")
	failing.startErr = errors.New("image not found")
	p, _ := newPool(t, failing, nil)
	_, err := p.Do(t.Context(), spec("shop", "r1"), &Request{})
	require.ErrorContains(t, err, "image not found")
	require.NotErrorIs(t, err, ErrRan)

	_, err = p.Do(t.Context(), Spec{Runtime: "nobody", Name: "shop", Revision: "r1"}, &Request{})
	require.ErrorIs(t, err, ErrNoRuntime)
	require.NotErrorIs(t, err, ErrRan)

	handlers, _ := newPool(t, &handlerOnlyRuntime{name: "fake"}, nil)
	_, err = handlers.Transform(t.Context(), spec("shop", "r1"), &Request{})
	require.ErrorIs(t, err, ErrNoRuntime)
	require.NotErrorIs(t, err, ErrRan)

	held := make(chan struct{})
	entered := make(chan struct{})
	busy := newFakeRuntime("fake")
	busy.serve = func(ctx context.Context, _ *Request) (*Response, error) {
		close(entered)
		<-held
		return &Response{Status: 200}, nil
	}
	full, _ := newPool(t, busy, func() []Option { return []Option{WithMaxInstances(1)} })
	served := make(chan error, 1)
	go func() {
		_, err := full.Do(context.Background(), spec("shop", "r1"), &Request{})
		served <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first request never reached its instance")
	}
	_, err = full.Do(t.Context(), spec("shop", "r1"), &Request{})
	require.ErrorIs(t, err, ErrAtCapacity)
	require.NotErrorIs(t, err, ErrRan)
	close(held)
	require.NoError(t, <-served)
}

func TestRanLeavesNoErrorAndARefusalAsTheyAre(t *testing.T) {
	require.NoError(t, Ran(nil))
	refused := fmt.Errorf("%w: shop is closed", ErrNotServable)
	require.Equal(t, refused, Ran(refused))
}

// A failure marked as one that ran reads as it did, so what a workload said reaches
// whoever reads it in its own words.
func TestAFailureThatRanReadsAsItDid(t *testing.T) {
	said := errors.New("may-open refused room-42: over its plan")
	marked := Ran(said)
	require.Equal(t, said.Error(), marked.Error())
	require.ErrorIs(t, marked, ErrRan)
	require.ErrorIs(t, marked, said)
}
