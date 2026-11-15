package rpc_test

import (
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	echov1 "github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1"
	"github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1/echov1connect"
)

// A node reaches its own service through the same generated client it reaches any
// other node's with, over the route its host keeps to itself.
func TestANodeCallsItselfThroughItsOwnClient(t *testing.T) {
	h := rpc.Self(newHost(t))
	require.Same(t, h, rpc.Self(h), "a Self host is not wrapped twice")
	serve(t, h, newEchoService())
	require.True(t, rpc.Serves(h, testProtocol))

	conn, err := rpc.NewClient(h, h.ID(), testProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	echo := echov1connect.NewEchoServiceClient(conn.HTTP(), conn.URL())

	res, err := echo.Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{Payload: []byte("me")}))
	require.NoError(t, err)
	require.Equal(t, []byte("me"), res.Msg.Payload)

	who, err := echo.Whoami(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
	require.NoError(t, err)
	require.Equal(t, h.ID().String(), who.Msg.Note, "the caller is the node itself")

	stream := echo.Volley(t.Context())
	for i := range 3 {
		require.NoError(t, stream.Send(&echov1.EchoRequest{Payload: []byte{byte(i)}}))
		got, err := stream.Receive()
		require.NoError(t, err)
		require.Equal(t, []byte{byte(i)}, got.Payload)
	}
	require.NoError(t, stream.CloseRequest())
	require.NoError(t, stream.CloseResponse())
}

func TestACallToItselfOnAProtocolItDoesNotServeNeverReachesAnything(t *testing.T) {
	h := rpc.Self(newHost(t))
	require.False(t, rpc.Serves(h, testProtocol))

	conn, err := rpc.NewClient(h, h.ID(), testProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	_, err = echov1connect.NewEchoServiceClient(conn.HTTP(), conn.URL()).
		Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
	require.ErrorIs(t, err, rpc.ErrNotServedHere)
	require.True(t, rpc.Unreached(err), "a caller may look elsewhere")
}

func TestAClosedServerNoLongerServesTheNodeItself(t *testing.T) {
	h := rpc.Self(newHost(t))
	srv := serve(t, h, newEchoService())
	require.NoError(t, srv.Close())
	<-srv.Done()
	require.False(t, rpc.Serves(h, testProtocol))

	srv = serve(t, h, newEchoService())
	require.True(t, rpc.Serves(h, testProtocol), "the protocol is free to listen on again")
	require.NoError(t, srv.Shutdown(t.Context()))
	require.False(t, rpc.Serves(h, testProtocol))
}

// A server still listening for the node's own calls keeps its protocol, though the
// libp2p handler was taken from under it.
func TestAServerListeningForTheNodeKeepsItsProtocol(t *testing.T) {
	h := rpc.Self(newHost(t))
	serve(t, h, newEchoService())
	h.RemoveStreamHandler(testProtocol)

	_, err := rpc.Listen(t.Context(), h, testProtocol, echoMux(newEchoService()))
	require.ErrorIs(t, err, rpc.ErrProtocolTaken)
	require.NotContains(t, h.Mux().Protocols(), testProtocol, "the refused server let go of what it took")
}

// A host that is not a Self cannot call itself: libp2p refuses, before the call
// reaches anything.
func TestAPlainHostCannotCallItself(t *testing.T) {
	h := newHost(t)
	serve(t, h, newEchoService())
	require.False(t, rpc.Serves(h, testProtocol))

	conn, err := rpc.NewClient(h, h.ID(), testProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	_, err = echov1connect.NewEchoServiceClient(conn.HTTP(), conn.URL()).
		Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
	require.Error(t, err)
	require.False(t, errors.Is(err, rpc.ErrNotServedHere))
	require.True(t, rpc.Unreached(err))
}

func echoMux(svc echov1connect.EchoServiceHandler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(echov1connect.NewEchoServiceHandler(svc))
	return mux
}
