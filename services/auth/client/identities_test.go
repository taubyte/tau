package client

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

type fakeIdentity struct {
	authv1connect.UnimplementedIdentityServiceHandler
}

func (fakeIdentity) Verify(_ context.Context, req *connect.Request[authv1.VerifyRequest]) (*connect.Response[authv1.Principal], error) {
	if req.Msg.GetToken() != "tok" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("revoked"))
	}
	return connect.NewResponse(&authv1.Principal{User: &authv1.User{Id: "user-1"}}), nil
}

func TestAnIdentityCarriesAuthsAnswer(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	server, err := mn.GenPeer()
	require.NoError(t, err)
	caller, err := mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, mn.ConnectAllButSelf())

	mux := http.NewServeMux()
	mux.Handle(authv1connect.NewIdentityServiceHandler(fakeIdentity{}))
	srv, err := rpc.Listen(t.Context(), server, Protocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })

	id, err := identityDialer{}.Dial(caller, server.ID())
	require.NoError(t, err)
	t.Cleanup(id.Close)

	user, err := id.Caller(t.Context(), "tok")
	require.NoError(t, err)
	require.Equal(t, "user-1", user)
	_, err = id.Caller(t.Context(), "bad")
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	require.Equal(t, "viewer", Viewer.String())
}
