package rpc_test

import (
	"context"
	"crypto/rand"
	"errors"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	echov1 "github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1"
	"github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1/echov1connect"
)

// answering is the echo service that does something to the call it is running once it
// has run it: loses its answer on the way back, or resets the stream it came on.
type answering struct {
	*echoService
	ran   atomic.Int32
	after func()
}

func (a *answering) Unary(ctx context.Context, req *connect.Request[echov1.EchoRequest]) (*connect.Response[echov1.EchoResponse], error) {
	a.ran.Add(1)
	a.after()
	return a.echoService.Unary(ctx, req)
}

// lostOn is an echo service on one host and a client on another whose answers are
// lost when the Losing says.
func lostOn(t *testing.T, after func(server, client host.Host, l *rpctest.Losing)) (*answering, echov1connect.EchoServiceClient, *rpctest.Losing) {
	t.Helper()
	server, client := twoHosts(t)
	l := rpctest.Lose(client, testProtocol)
	svc := &answering{echoService: newEchoService()}
	svc.after = func() { after(server, client, l) }
	serve(t, server, svc)
	conn, err := rpc.NewClient(l, server.ID(), testProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	return svc, echov1connect.NewEchoServiceClient(conn.HTTP(), conn.URL()), l
}

func TestAnAnswerLostWhileItsBodyWasReadIsLost(t *testing.T) {
	svc, echo, l := lostOn(t, func(_, _ host.Host, l *rpctest.Losing) {
		if l.Lost() == 0 {
			l.Next()
		}
	})

	_, err := echo.Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{Payload: []byte("ran")}))
	require.Error(t, err)
	require.True(t, rpc.Lost(err), "an answer lost after its headers came was not named lost: %v", err)
	require.False(t, rpc.Unreached(err), "a call the service ran was taken for one that never reached it")
	require.False(t, connect.IsWireError(err), "the service sent no error")
	require.Contains(t, err.Error(), "the answer was lost")
	require.EqualValues(t, 1, svc.ran.Load())
	require.Equal(t, 1, l.Lost())

	res, err := echo.Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{Payload: []byte("again")}))
	require.NoError(t, err, "the client did not open a new stream after the one that broke")
	require.Equal(t, []byte("again"), res.Msg.Payload)
}

// resetTo resets the stream server holds from client on the test protocol.
func resetTo(server host.Host, client peer.ID) {
	for _, c := range server.Network().ConnsToPeer(client) {
		for _, s := range c.GetStreams() {
			if s.Protocol() == testProtocol {
				s.Reset()
			}
		}
	}
}

// AN ANSWER LOST BEFORE ITS HEADERS CAME IS LOST, and Unknown as one lost in its body
// is: never Unavailable, which a write carrying no id is sent again on. The service
// reset the stream once it ran the call, or the stream broke as the headers came.
func TestAnAnswerLostBeforeItsHeadersCameIsLost(t *testing.T) {
	var once atomic.Bool
	reset, byServer, _ := lostOn(t, func(server, client host.Host, _ *rpctest.Losing) {
		if once.CompareAndSwap(false, true) {
			resetTo(server, client.ID())
		}
	})
	broke, byClient, l := lostOn(t, func(_, _ host.Host, l *rpctest.Losing) {
		if l.Lost() == 0 {
			l.NextBeforeHeaders()
		}
	})

	for _, echo := range []echov1connect.EchoServiceClient{byServer, byClient} {
		_, err := echo.Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
		require.Error(t, err)
		require.True(t, rpc.Lost(err), "a stream reset after the service ran the call was not named lost: %v", err)
		require.False(t, rpc.Unreached(err))
		require.False(t, connect.IsWireError(err), "the service sent no error")
		require.Equal(t, connect.CodeUnknown, connect.CodeOf(err), "%v", err)
		require.True(t, rpc.Reads{}.Again(err))
	}
	require.EqualValues(t, 1, reset.ran.Load())
	require.EqualValues(t, 1, broke.ran.Load())
	require.Equal(t, 1, l.Lost())
}

func TestAReadWhoseAnswerWasLostBeforeItsHeadersIsAskedAgainAndAnswers(t *testing.T) {
	server, client := twoHosts(t)
	l := rpctest.Lose(client, testProtocol)
	svc := &answering{echoService: newEchoService(), after: func() {}}
	serve(t, server, svc)
	r := rpc.Reach(patient, at(server.ID()), echoes{t: t, h: l})
	t.Cleanup(func() { r.Close() })

	l.NextBeforeHeaders()
	var errs []error
	var got []byte
	err := r.Repeat(t.Context(), rpc.Reads{}, func(ctx context.Context, echo echov1connect.EchoServiceClient) error {
		res, err := echo.Unary(ctx, connect.NewRequest(&echov1.EchoRequest{Payload: []byte("read")}))
		errs = append(errs, err)
		if err == nil {
			got = res.Msg.Payload
		}
		return err
	})
	require.NoError(t, err, "a read whose answer was lost before its headers was not asked again")
	require.Equal(t, []byte("read"), got)
	require.Len(t, errs, 2)
	require.True(t, rpc.Lost(errs[0]), "%v", errs[0])
	require.NotEqual(t, connect.CodeUnavailable, connect.CodeOf(errs[0]), "%v", errs[0])
	require.Equal(t, 1, l.Lost())
	require.EqualValues(t, 2, svc.ran.Load())
}

func TestAStreamedAnswerLostPartWayIsLost(t *testing.T) {
	_, echo, l := lostOn(t, func(_, _ host.Host, _ *rpctest.Losing) {})

	l.Next()
	stream, err := echo.Countdown(t.Context(), connect.NewRequest(&echov1.EchoRequest{Count: 1}))
	require.NoError(t, err)
	require.False(t, stream.Receive(), "a message came on a stream that broke after its headers")
	require.True(t, rpc.Lost(stream.Err()), "%v", stream.Err())
	stream.Close()
}

// cutStream is where a test cuts a streamed answer, and what connect then says.
type cutStream struct {
	name    string
	count   int32
	payload int
	after   int
	got     int
	code    connect.Code
	says    string
}

// A STREAMED ANSWER CUT BETWEEN ITS MESSAGES, INSIDE ONE OR AFTER ITS END IS LOST,
// whichever of connect's errors names the cut, and never Unavailable. Each cut is
// after as many frames of the answer's data, a message being a frame unless it is
// larger than one. The payloads are random, so compressing one leaves it as large.
func TestAStreamedAnswerCutMidEnvelopeIsLost(t *testing.T) {
	cuts := []cutStream{
		{name: "between its messages", count: 2, payload: 1, after: 1, got: 1, code: connect.CodeInvalidArgument, says: "incomplete envelope"},
		{name: "inside a message", count: 1, payload: 64 << 10, after: 1, got: 0, code: connect.CodeUnknown, says: "read enveloped message"},
		{name: "after the end of the stream", count: 1, payload: 1, after: 2, got: 1, code: connect.CodeInternal, says: "after end-stream message"},
	}
	for _, c := range cuts {
		t.Run(c.name, func(t *testing.T) {
			svc, echo, l := lostOn(t, func(_, _ host.Host, _ *rpctest.Losing) {})
			close(svc.gate)

			payload := make([]byte, c.payload)
			rand.Read(payload)
			l.NextAfterData(c.after)
			stream, err := echo.Countdown(t.Context(), connect.NewRequest(&echov1.EchoRequest{Count: c.count, Payload: payload}))
			require.NoError(t, err)
			var got int
			for stream.Receive() {
				got++
			}
			err = stream.Err()
			stream.Close()
			require.Equal(t, c.got, got)
			require.True(t, rpc.Lost(err), "%v", err)
			require.False(t, connect.IsWireError(err), "the service sent no error")
			require.NotEqual(t, connect.CodeUnavailable, connect.CodeOf(err), "%v", err)
			require.Equal(t, c.code, connect.CodeOf(err), "%v", err)
			require.Contains(t, err.Error(), c.says)
			require.Equal(t, 1, l.Lost())
		})
	}
}

func TestAReadWhoseAnswerWasLostIsAskedAgainAndAnswers(t *testing.T) {
	server, client := twoHosts(t)
	l := rpctest.Lose(client, testProtocol)
	serve(t, server, newEchoService())
	r := rpc.Reach(patient, at(server.ID()), echoes{t: t, h: l})
	t.Cleanup(func() { r.Close() })

	l.Next()
	var got []byte
	err := r.Repeat(t.Context(), rpc.Reads{}, func(ctx context.Context, echo echov1connect.EchoServiceClient) error {
		res, err := echo.Unary(ctx, connect.NewRequest(&echov1.EchoRequest{Payload: []byte("read")}))
		if err == nil {
			got = res.Msg.Payload
		}
		return err
	})
	require.NoError(t, err, "a read whose answer was lost was not asked again")
	require.Equal(t, []byte("read"), got)
	require.Equal(t, 1, l.Lost())

	require.True(t, rpc.Reads{}.Again(connect.NewError(connect.CodeUnavailable, errors.New("electing"))))
	require.True(t, rpc.Reads{}.Again(unreachedError(t)))
	require.False(t, rpc.Reads{}.Again(connect.NewError(connect.CodeInvalidArgument, errors.New("no such name"))))
	require.False(t, rpc.Reads{}.Again(context.Canceled))
}

// resetting is a host whose streams reset on their first write, so nothing is ever
// sent on them.
type resetting struct{ host.Host }

func (r resetting) NewStream(ctx context.Context, p peer.ID, pids ...protocol.ID) (network.Stream, error) {
	s, err := r.Host.NewStream(ctx, p, pids...)
	if err != nil {
		return nil, err
	}
	return resetOnWrite{s}, nil
}

type resetOnWrite struct{ network.Stream }

func (s resetOnWrite) Write([]byte) (int, error) {
	s.Stream.Reset()
	return 0, network.ErrReset
}

func TestAStreamResetBeforeTheRequestWasWrittenLostNoAnswer(t *testing.T) {
	server, client := twoHosts(t)
	svc := newEchoService()
	serve(t, server, svc)
	conn, err := rpc.NewClient(resetting{client}, server.ID(), testProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)

	_, err = echov1connect.NewEchoServiceClient(conn.HTTP(), conn.URL()).Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
	require.Error(t, err)
	require.False(t, rpc.Lost(err), "a call that was never written was named lost: %v", err)
}

func TestNoAnswerTheServiceSentOrTheCallerLeftIsLost(t *testing.T) {
	h := newHarness(t)
	_, err := h.client.Fail(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
	require.Error(t, err)
	require.False(t, rpc.Lost(err), "the service's own refusal was named lost")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := h.client.Park(ctx, connect.NewRequest(&echov1.EchoRequest{}))
		done <- err
	}()
	<-h.svc.parked
	cancel()
	err = <-done
	require.Error(t, err)
	require.False(t, rpc.Lost(err), "a call its caller left was named lost: %v", err)

	require.False(t, rpc.Lost(unreachedError(t)), "a call that never reached the service was named lost")
}

// refusingFirst is the echo service refusing its first calls Aborted, which connect
// answers with status 409 and the error in the body, and answering every call after.
type refusingFirst struct {
	*echoService
	refuse int32
	ran    atomic.Int32
}

func (r *refusingFirst) Unary(ctx context.Context, req *connect.Request[echov1.EchoRequest]) (*connect.Response[echov1.EchoResponse], error) {
	if r.ran.Add(1) <= r.refuse {
		return nil, connect.NewError(connect.CodeAborted, errors.New("not now"))
	}
	return r.echoService.Unary(ctx, req)
}

// A REFUSAL WHOSE BODY WAS LOST ON THE WAY BACK IS LOST, under the code connect gives
// its status: never Unavailable, which a write carrying no id is sent again on.
func TestARefusalLostWhileItsBodyWasReadIsLostUnderItsStatusCode(t *testing.T) {
	server, client := twoHosts(t)
	l := rpctest.Lose(client, testProtocol)
	svc := &refusingFirst{echoService: newEchoService(), refuse: 2}
	serve(t, server, svc)
	conn, err := rpc.NewClient(l, server.ID(), testProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	echo := echov1connect.NewEchoServiceClient(conn.HTTP(), conn.URL())

	l.Next()
	_, err = echo.Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
	require.True(t, rpc.Lost(err), "a refusal whose body was lost was not named lost: %v", err)
	require.Equal(t, connect.CodeUnknown, connect.CodeOf(err), "the code is not the one connect gives a 409: %v", err)
	require.False(t, connect.IsWireError(err), "the service's error never came")
	require.False(t, rpc.Unreached(err), "a call the service ran was taken for one that never reached it")
	require.Contains(t, err.Error(), "409")
	require.True(t, rpc.Reads{}.Again(err))
	require.Equal(t, 1, l.Lost())

	_, err = echo.Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
	require.Equal(t, connect.CodeAborted, connect.CodeOf(err), "%v", err)
	require.True(t, connect.IsWireError(err))
	require.False(t, rpc.Lost(err), "a refusal that came whole was named lost")
	require.EqualValues(t, 2, svc.ran.Load())
}

func TestAReadWhoseRefusalWasLostIsAskedAgainAndAnswers(t *testing.T) {
	server, client := twoHosts(t)
	l := rpctest.Lose(client, testProtocol)
	svc := &refusingFirst{echoService: newEchoService(), refuse: 1}
	serve(t, server, svc)
	r := rpc.Reach(patient, at(server.ID()), echoes{t: t, h: l})
	t.Cleanup(func() { r.Close() })

	l.Next()
	var got []byte
	err := r.Repeat(t.Context(), rpc.Reads{}, func(ctx context.Context, echo echov1connect.EchoServiceClient) error {
		res, err := echo.Unary(ctx, connect.NewRequest(&echov1.EchoRequest{Payload: []byte("read")}))
		if err == nil {
			got = res.Msg.Payload
		}
		return err
	})
	require.NoError(t, err, "a read whose refusal was lost was not asked again")
	require.Equal(t, []byte("read"), got)
	require.Equal(t, 1, l.Lost())
	require.EqualValues(t, 2, svc.ran.Load())
}
