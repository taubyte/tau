package auth

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// accounts is a fake identity: subject "1" is linked, anything else is not.
type accounts struct{ err error }

func (a accounts) Admit(_ context.Context, c Caller) (Admission, error) {
	if a.err != nil {
		return Admission{}, a.err
	}
	if c.Subject != "1" {
		return Admission{Reason: "no account is linked to " + c.Login}, nil
	}
	return Admission{Admitted: true, Accounts: []string{"acct-" + c.Forge}}, nil
}

// identityClient is auth's IdentityService, auth started on a node that runs
// running beside it, reached from another node.
func identityClient(t *testing.T, running ...any) authv1connect.IdentityServiceClient {
	t.Helper()
	mn := peertest.Net(t)
	n := newNode(t, mn, append([]any{shared{}}, running...)...)
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	client := reach(t, mn, newNode(t, mn), n)
	return authv1connect.NewIdentityServiceClient(client.HTTP(), client.URL())
}

func TestANodesIdentityAdmitsWhoeverItSays(t *testing.T) {
	got, err := identityClient(t, AdmitAll{}).Admit(t.Context(), connect.NewRequest(&authv1.Caller{Forge: "github.com", Subject: "42"}))
	require.NoError(t, err)
	require.True(t, got.Msg.GetAdmitted())
}

func TestAComposedIdentityDecidesAdmission(t *testing.T) {
	c := identityClient(t, accounts{})

	got, err := c.Admit(t.Context(), connect.NewRequest(&authv1.Caller{Forge: "github.com", Subject: "1", Login: "ada"}))
	require.NoError(t, err)
	require.True(t, got.Msg.GetAdmitted())
	require.Equal(t, []string{"acct-github.com"}, got.Msg.GetAccounts())

	got, err = c.Admit(t.Context(), connect.NewRequest(&authv1.Caller{Forge: "github.com", Subject: "2", Login: "bob"}))
	require.NoError(t, err)
	require.False(t, got.Msg.GetAdmitted())
	require.Equal(t, "no account is linked to bob", got.Msg.GetReason())

	_, err = c.Admit(t.Context(), connect.NewRequest(&authv1.Caller{Forge: "github.com"}))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestAnIdentityThatCannotAnswerIsUnavailable(t *testing.T) {
	c := identityClient(t, accounts{err: errors.New("accounts unreachable")})
	_, err := c.Admit(t.Context(), connect.NewRequest(&authv1.Caller{Forge: "github.com", Subject: "1"}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}
