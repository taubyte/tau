package rpc_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	echov1 "github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1"
	"github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1/echov1connect"
)

// patient is a retry long enough for something to come up while a test waits.
var patient = rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: 5 * time.Second}

func TestARetryFillsItsDefaultsAndRefusesWhatCannotWork(t *testing.T) {
	d := rpc.Retry{}.Defaults()
	require.Equal(t, rpc.DefaultRetryFirst, d.First)
	require.Equal(t, rpc.DefaultRetryMax, d.Max)
	require.Equal(t, rpc.DefaultRetryFor, d.For)
	require.Equal(t, rpc.Retry{First: time.Second, Max: time.Minute, For: time.Hour}, rpc.Retry{First: time.Second, Max: time.Minute, For: time.Hour}.Defaults())

	require.NoError(t, rpc.Retry{}.Check())
	require.Error(t, rpc.Retry{First: -time.Second}.Check())
	require.Error(t, rpc.Retry{For: -time.Second}.Check())
	require.Error(t, rpc.Retry{First: time.Minute, Max: time.Second}.Check())
}

func TestAServiceNobodyServesYetIsWaitedFor(t *testing.T) {
	other := newHost(t)
	route := new(moving)
	d := newDials()
	r := rpc.Reach(patient, route, d)

	time.AfterFunc(50*time.Millisecond, func() { route.to(other.ID()) })
	got, err := r.Now(t.Context())
	require.NoError(t, err, "a call made before the service was anywhere failed instead of waiting")
	require.NotNil(t, got)
	require.Equal(t, 1, d.count())
}

// echoes dials the echo service from h, closing what it opened when the test ends.
type echoes struct {
	t *testing.T
	h host.Host
}

func (e echoes) Dial(p peer.ID) (echov1connect.EchoServiceClient, error) {
	conn, err := rpc.NewClient(e.h, p, testProtocol)
	if err != nil {
		return nil, err
	}
	e.t.Cleanup(conn.Close)
	return echov1connect.NewEchoServiceClient(conn.HTTP(), conn.URL()), nil
}

// A service this node starts later is waited for here, reached over the route the
// node keeps to itself.
func TestAServiceThisNodeStartsLaterIsWaitedForHere(t *testing.T) {
	h := rpc.Self(newHost(t))
	r := rpc.Reach(patient, at(h.ID()), echoes{t: t, h: h})
	t.Cleanup(func() { r.Close() })

	listened := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() {
		srv, err := rpc.Listen(t.Context(), h, testProtocol, echoMux(newEchoService()))
		if err == nil {
			t.Cleanup(func() { srv.Close() })
		}
		listened <- err
	})
	err := r.Do(t.Context(), func(echo echov1connect.EchoServiceClient) error {
		_, err := echo.Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{Payload: []byte("later")}))
		return err
	})
	require.NoError(t, <-listened)
	require.NoError(t, err, "the service this node started later was not reached")
}

func TestAWaitEndsWhenTheRetryRunsOut(t *testing.T) {
	r := rpc.Reach(rpc.Retry{First: time.Millisecond, Max: time.Millisecond, For: 50 * time.Millisecond}, nobody{}, refused{t})

	began := time.Now()
	_, err := r.Now(t.Context())
	require.ErrorIs(t, err, errNobody, "the reason is the route's, said once the retry ran out")
	require.GreaterOrEqual(t, time.Since(began), 50*time.Millisecond, "it gave up before its retry ran out")
}

func TestAWaitEndsWithItsCaller(t *testing.T) {
	r := rpc.Reach(patient, nobody{}, refused{t})

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, err := r.Now(ctx)
	require.Error(t, err)
	require.Less(t, time.Since(began), time.Second, "a caller that left was kept waiting for the whole retry")
}

func TestACallThatNeverReachedTheServiceIsMadeAgain(t *testing.T) {
	other := newHost(t)
	d := newDials()
	r := rpc.Reach(patient, at(other.ID()), d)

	calls := 0
	err := r.Do(t.Context(), func(*arm) error {
		calls++
		if calls < 3 {
			return unreachedError(t)
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 3, calls)
	require.Equal(t, 3, d.count(), "each attempt after an unreached call opened a fresh client")
}

func TestACallThatReachedTheServiceIsNeverMadeAgain(t *testing.T) {
	other := newHost(t)
	r := rpc.Reach(patient, at(other.ID()), newDials())

	answered := errors.New("the service said no")
	calls := 0
	err := r.Do(t.Context(), func(*arm) error { calls++; return answered })
	require.ErrorIs(t, err, answered)
	require.Equal(t, 1, calls, "a call the service answered was repeated")

	require.ErrorIs(t, rpc.Reach(quick, nobody{}, refused{t}).Do(t.Context(), func(*arm) error { return nil }), errNobody)
}

func TestARetryThatRunsOutAnswersTheLastUnreachedCall(t *testing.T) {
	other := newHost(t)
	r := rpc.Reach(quick, at(other.ID()), newDials())
	err := r.Do(t.Context(), func(*arm) error { return unreachedError(t) })
	require.True(t, rpc.Unreached(err))
}

// unreachedError is what a call to a node that does not speak the protocol answers.
func unreachedError(t *testing.T) error {
	t.Helper()
	from, to := twoHosts(t)
	conn, err := rpc.NewClient(from, to.ID(), testProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	_, err = echov1connect.NewEchoServiceClient(conn.HTTP(), conn.URL()).Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
	require.Error(t, err)
	return err
}

func TestACallToANodeThatDoesNotServeTheProtocolNeverReachedIt(t *testing.T) {
	err := unreachedError(t)
	require.True(t, rpc.Unreached(err), "a refused stream was taken for an answer: %v", err)
	require.Contains(t, err.Error(), "not reached")

	h := newHarness(t)
	_, err = h.client.Fail(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
	require.Error(t, err)
	require.False(t, rpc.Unreached(err), "an answer from the service was taken for an unreached call")
}

// A NODE STILL LISTED AS SERVING A PROTOCOL IT DOES NOT SERVE is handed the stream
// before it answers, so its refusal comes after the dial: on the call, as a reset,
// or as a conn that closed before the call was sent. Which one is timing, so it is
// asked more than once.
func TestACallToANodeListedForAProtocolItDoesNotServeNeverReachedIt(t *testing.T) {
	from, to := twoHosts(t)
	require.Eventually(t, func() bool {
		known, err := from.Peerstore().GetProtocols(to.ID())
		return err == nil && len(known) > 0
	}, 5*time.Second, 10*time.Millisecond, "identify never told the caller what the node serves")
	require.NoError(t, from.Peerstore().AddProtocols(to.ID(), testProtocol))

	for range 20 {
		conn, err := rpc.NewClient(from, to.ID(), testProtocol)
		require.NoError(t, err)
		_, err = echov1connect.NewEchoServiceClient(conn.HTTP(), conn.URL()).Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
		conn.Close()
		require.True(t, rpc.Unreached(err), "a refusal after the dial was taken for an answer: %v", err)
	}
}

func TestDoTriesUntilACallSucceedsOrTheRetryRunsOut(t *testing.T) {
	var calls atomic.Int32
	err := patient.Do(t.Context(), func() error {
		if calls.Add(1) < 3 {
			return errors.New("not yet")
		}
		return nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load())

	brief := rpc.Retry{First: time.Millisecond, Max: time.Millisecond, For: 20 * time.Millisecond}
	never := errors.New("never")
	require.ErrorIs(t, brief.Do(t.Context(), func() error { return never }), never)

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	calls.Store(0)
	require.ErrorIs(t, patient.Do(gone, func() error { calls.Add(1); return never }), never)
	require.EqualValues(t, 1, calls.Load(), "a caller already gone was waited for")
}

var (
	errLost    = errors.New("the answer was lost")
	errRefused = errors.New("the service refused it")
)

// lostAnswers is a write whose lost answer is asked again, and nothing else.
type lostAnswers struct{}

func (lostAnswers) Again(err error) bool { return errors.Is(err, errLost) }

func TestAWriteIsAskedAgainOnlyWhileItsAnswerSaysSo(t *testing.T) {
	var calls atomic.Int32
	err := patient.Repeat(t.Context(), lostAnswers{}, func(context.Context) error {
		if calls.Add(1) < 3 {
			return errLost
		}
		return nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load())

	calls.Store(0)
	err = patient.Repeat(t.Context(), lostAnswers{}, func(context.Context) error {
		if calls.Add(1) < 2 {
			return errLost
		}
		return errRefused
	})
	require.ErrorIs(t, err, errRefused)
	require.EqualValues(t, 2, calls.Load(), "a refusal was asked again")
}

func TestAWriteAskedAgainStopsWhenTheRetryRunsOut(t *testing.T) {
	var calls atomic.Int32
	began := time.Now()
	err := quick.Repeat(t.Context(), lostAnswers{}, func(context.Context) error { calls.Add(1); return errLost })
	require.ErrorIs(t, err, errLost, "the caller is told the last answer")
	require.GreaterOrEqual(t, time.Since(began), quick.For, "it gave up before its retry ran out")
	require.Greater(t, calls.Load(), int32(1))
}

// A CALL THE BOUND CUTS SHORT IS NO ANSWER: the caller is told what the service said
// before it, not that the bound ran out.
func TestACallCutAtTheBoundLeavesTheAnswerBeforeIt(t *testing.T) {
	bound := rpc.Retry{First: time.Millisecond, Max: time.Millisecond, For: 30 * time.Millisecond}
	var calls atomic.Int32
	err := bound.Repeat(t.Context(), lostAnswers{}, func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			return errLost
		}
		<-ctx.Done()
		return ctx.Err()
	})
	require.ErrorIs(t, err, errLost)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 2, calls.Load())
}

func TestAWriteAskedAgainStopsWithItsCaller(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	var calls atomic.Int32
	began := time.Now()
	err := rpc.Retry{First: time.Minute, Max: time.Minute}.Repeat(ctx, lostAnswers{}, func(context.Context) error { calls.Add(1); return errLost })
	require.ErrorIs(t, err, errLost)
	require.EqualValues(t, 1, calls.Load())
	require.Less(t, time.Since(began), time.Second, "a caller that left was kept waiting for the whole retry")
}

// A REPEAT ENDS AT ITS BOUND, whatever runs within it: a reacher waiting for a node it
// cannot reach, for its node's longer bound, stops there too, so a repeat never
// reaches a node after the bound the node keeps an id for.
func TestAWriteAskedAgainIsCutAtItsBoundWithinTheCall(t *testing.T) {
	other := newHost(t)
	r := rpc.Reach(rpc.Retry{First: time.Millisecond, Max: time.Millisecond, For: time.Minute}, at(other.ID()), newDials())
	bound := rpc.Retry{First: time.Millisecond, Max: time.Millisecond, For: 50 * time.Millisecond}

	unreached := unreachedError(t)
	var first, later atomic.Int32
	began := time.Now()
	err := bound.Repeat(t.Context(), lostAnswers{}, func(ctx context.Context) error {
		if first.Add(1) == 1 {
			_, limited := ctx.Deadline()
			require.False(t, limited, "the first call, carrying an id no node has seen, was bounded")
			return errLost
		}
		deadline, limited := ctx.Deadline()
		require.True(t, limited)
		require.WithinDuration(t, began.Add(bound.For), deadline, 20*time.Millisecond)
		return r.Do(ctx, func(*arm) error { later.Add(1); return unreached })
	})
	require.Error(t, err)
	require.Less(t, time.Since(began), 10*time.Second, "a call within the repeat outlasted its bound")
	require.Positive(t, later.Load())

	err = rpc.Reach(rpc.Retry{First: time.Millisecond, Max: time.Millisecond, For: time.Minute}, at(other.ID()), newDials()).
		Repeat(t.Context(), lostAnswers{}, func(context.Context, *arm) error { return errRefused })
	require.ErrorIs(t, err, errRefused, "a reacher's repeat hands back what its service answered")
}
