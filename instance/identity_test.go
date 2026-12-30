package instance

import (
	"context"
	"errors"
	"testing"

	"github.com/taubyte/tau/core/service"

	"github.com/taubyte/tau/pkg/clients/git/fake"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	authService "github.com/taubyte/tau/services/auth"
)

// linked admits the fake forge's only user.
type linked struct{ closed bool }

func (l *linked) Admit(_ context.Context, c authService.Caller) (authService.Admission, error) {
	return authService.Admission{Admitted: c.Subject == fake.Subject, Reason: "not linked"}, nil
}

func (l *linked) Close() error { l.closed = true; return nil }

// identityFor builds auth's identity as a composer would.
type identityFor struct {
	id     authService.Identity
	err    error
	handed Host
}

func (identityFor) For() string { return service.Auth }

func (i *identityFor) Provide(h Host) (any, error) {
	i.handed = h
	if i.err != nil || i.id == nil {
		return nil, i.err
	}
	return i.id, nil
}

func TestAComposedIdentityIsWhatAuthAnswersWith(t *testing.T) {
	mn := peertest.Net(t)
	id := &linked{}
	builds := &identityFor{id: id}
	p := mockPeer(t, mn)
	n, err := New(p, rooted(t, Config{Services: []string{service.Auth}}), shipped(), withKVDB(&memFactory{}), WithProvider(builds))
	require.NoError(t, err)
	t.Cleanup(func() { n.Close() })
	require.NoError(t, n.Start(t.Context()))
	require.Equal(t, p.Host(), builds.handed.Peer().Host(), "handed the instance it runs on")

	client, err := rpc.NewClient(callerOf(t, mn, p).Host(), p.ID(), authService.Protocol)
	require.NoError(t, err)
	defer client.Close()
	identities := authv1connect.NewIdentityServiceClient(client.HTTP(), client.URL())

	got, err := rpctest.Again(t, func() (*connect.Response[authv1.Admission], error) {
		return identities.Admit(t.Context(), connect.NewRequest(&authv1.Caller{Forge: "github.com", Subject: "someone-else"}))
	})
	require.NoError(t, err)
	require.False(t, got.Msg.GetAdmitted())
	require.Equal(t, "not linked", got.Msg.GetReason())

	require.NoError(t, n.Close())
	require.True(t, id.closed, "an identity that can be closed is closed with the node")
}

func TestWhatWithProviderRefuses(t *testing.T) {
	mn := peertest.Net(t)
	_, err := New(mockPeer(t, mn), rooted(t, Config{Services: []string{service.Manifests}}), shipped(), WithProvider(nil))
	require.Error(t, err)

	unbuilt := &identityFor{}
	_, err = New(mockPeer(t, mn), rooted(t, Config{Services: []string{service.Manifests}}), shipped(), WithProvider(unbuilt))
	require.NoError(t, err, "a provider for a service the node does not run is not asked")
	require.Nil(t, unbuilt.handed)

	for name, build := range map[string]*identityFor{
		"fails":   {err: errors.New("no accounts")},
		"nothing": {},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(mockPeer(t, mn), rooted(t, Config{Services: []string{service.Auth}}), shipped(), withKVDB(&memFactory{}), WithProvider(build))
			require.Error(t, err)
		})
	}
}
