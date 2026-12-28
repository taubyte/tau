package rpctest_test

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	echov1 "github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1"
	"github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1/echov1connect"
)

const echoed = protocol.ID("/rpctest/echo/v1")

// echo answers every Unary with what it was sent, counting the calls it ran.
type echo struct {
	echov1connect.UnimplementedEchoServiceHandler
	ran atomic.Int32
}

func (e *echo) Unary(_ context.Context, req *connect.Request[echov1.EchoRequest]) (*connect.Response[echov1.EchoResponse], error) {
	e.ran.Add(1)
	return connect.NewResponse(&echov1.EchoResponse{Payload: req.Msg.Payload}), nil
}

// echoing is a node serving echo, and a caller connected to it.
func echoing(t *testing.T) (server, caller host.Host, svc *echo) {
	t.Helper()
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	server, err := mn.GenPeer()
	require.NoError(t, err)
	caller, err = mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, mn.ConnectAllButSelf())

	svc = &echo{}
	mux := http.NewServeMux()
	mux.Handle(echov1connect.NewEchoServiceHandler(svc))
	l, err := rpc.Listen(t.Context(), server, echoed, mux)
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	return server, caller, svc
}

func dial(t *testing.T, h host.Host, at peer.ID) echov1connect.EchoServiceClient {
	t.Helper()
	c, err := rpc.NewClient(h, at, echoed)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return echov1connect.NewEchoServiceClient(c.HTTP(), c.URL())
}

func say(ctx context.Context, c echov1connect.EchoServiceClient, what string) (string, error) {
	res, err := c.Unary(ctx, connect.NewRequest(&echov1.EchoRequest{Payload: []byte(what)}))
	if err != nil {
		return "", err
	}
	return string(res.Msg.Payload), nil
}

func TestAnAnswerIsLostOnceForEachTimeItIsTold(t *testing.T) {
	server, caller, svc := echoing(t)
	l := rpctest.Lose(caller, echoed)
	c := dial(t, l, server.ID())

	got, err := say(t.Context(), c, "kept")
	require.NoError(t, err)
	require.Equal(t, "kept", got)
	require.Zero(t, l.Lost())

	l.Next()
	l.Next()
	for range 2 {
		_, err = say(t.Context(), c, "lost")
		require.True(t, rpc.Lost(err), "%v", err)
	}
	require.Equal(t, 2, l.Lost())
	require.EqualValues(t, 3, svc.ran.Load(), "a lost answer is one the service gave")

	got, err = say(t.Context(), c, "after")
	require.NoError(t, err)
	require.Equal(t, "after", got)
	require.Equal(t, 2, l.Lost())
}

func TestAStreamOnAnotherProtocolLosesNothing(t *testing.T) {
	server, caller, _ := echoing(t)
	l := rpctest.Lose(caller, "/rpctest/other/v1")
	c := dial(t, l, server.ID())

	l.Next()
	got, err := say(t.Context(), c, "kept")
	require.NoError(t, err)
	require.Equal(t, "kept", got)
	require.Zero(t, l.Lost())
}

func TestAStreamThatCannotOpenIsTheHostsError(t *testing.T) {
	_, caller, _ := echoing(t)
	l := rpctest.Lose(caller, echoed)
	_, err := l.NewStream(t.Context(), peer.ID("nobody"), echoed)
	require.Error(t, err)
}

func TestANodeLosingAnswersReachesOthersThroughItsLosingHost(t *testing.T) {
	n := servicetest.New(t, peertest.Net(t))
	lossy, l := rpctest.LoseOn(n.Node, echoed)
	require.Equal(t, host.Host(l), lossy.Host())
	require.Equal(t, n.ID(), lossy.ID())
}
