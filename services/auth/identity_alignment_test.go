package auth

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer/peertest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	authmock "github.com/taubyte/tau/services/auth/mock"
	plmclient "github.com/taubyte/tau/services/plm/client"
)

// verified is who a service reading callers with auth is told a token is, through the
// client it reads them with: the user of a token auth issued, and an unauthenticated
// stranger for one it did not.
func verified(t *testing.T, h host.Host, at libp2ppeer.ID, token string) []string {
	t.Helper()
	pool, err := plmclient.NewPool(h, discovery.Static(at), plmclient.AuthProtocol, 1)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	callers, err := plmclient.Identities(pool)
	require.NoError(t, err)
	user, err := callers.Caller(t.Context(), token)
	require.NoError(t, err)
	_, err = callers.Caller(t.Context(), "tau_000000000000000000000000_x")
	return []string{"caller: " + user, fmt.Sprintf("stranger: %s", connect.CodeOf(err))}
}

// The identities mock tells a service who a token is as auth does.
func TestTheIdentitiesMockAnswersAsAuthDoes(t *testing.T) {
	f := newFx(t)
	user, token := f.local("dev", authv1.Role_ROLE_MEMBER, authv1.Capability_CAPABILITY_LOGIN)
	want := verified(t, f.n.Peer().Host(), f.n.Peer().ID(), token)

	ids := authmock.NewIdentities()
	ids.Issue(token, user.GetId())
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.Auth, authmock.NewLinks().On(node.For(t, service.Auth)).Verifying(ids))
	reader := servicetest.New(t, mn, node)
	require.Eventually(t, func() bool { return len(reader.Find(Protocol).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, want, verified(t, reader.Host(), node.ID(), token))
	require.Equal(t, 2, ids.Asked())

	ids.Fail(connect.NewError(connect.CodeUnavailable, errors.New("down")))
	pool, err := plmclient.NewPool(reader.Host(), discovery.Static(node.ID()), plmclient.AuthProtocol, 1)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	callers, err := plmclient.Identities(pool)
	require.NoError(t, err)
	_, err = callers.Caller(t.Context(), token)
	require.Error(t, err, "an auth that cannot answer verifies nobody")
}
