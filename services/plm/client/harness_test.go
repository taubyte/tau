package client

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/protocol"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// The fixture is mocknet only; discovery.Static supplies the peers.

// anyProtocol is a protocol other than plm's, which is all the pool tests need.
var anyProtocol = rpc.Protocol(authv1connect.IdentityServiceName)

type fakeIdentity struct {
	authv1connect.UnimplementedIdentityServiceHandler
}

func (fakeIdentity) Verify(_ context.Context, req *connect.Request[authv1.VerifyRequest]) (*connect.Response[authv1.Principal], error) {
	if req.Msg.GetToken() != "tok" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("revoked"))
	}
	return connect.NewResponse(&authv1.Principal{User: &authv1.User{Id: "user-1"}}), nil
}

func newMocknet(t testing.TB) mocknet.Mocknet {
	t.Helper()
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	return mn
}

func newHost(t testing.TB, mn mocknet.Mocknet) host.Host {
	t.Helper()
	h, err := mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())
	return h
}

// serveAuth mounts auth's IdentityService on a fresh mocknet host and returns
// it: any real service on anyProtocol will do for what the pool tests ask.
func serveAuth(t testing.TB, mn mocknet.Mocknet) host.Host {
	t.Helper()
	h := newHost(t, mn)
	mux := http.NewServeMux()
	mux.Handle(authv1connect.NewIdentityServiceHandler(fakeIdentity{}))
	serve(t, h, anyProtocol, mux)
	return h
}

func serve(t testing.TB, h host.Host, id protocol.ID, handler http.Handler) {
	t.Helper()
	srv, err := rpc.Listen(t.Context(), h, id, handler)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
}
