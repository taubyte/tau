package auth

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
)

// following is a member of auth's group that another leads.
type following struct {
	*raft.MockCluster
	leader libp2ppeer.ID
	err    error
}

func (following) IsLeader() bool                   { return false }
func (f following) Leader() (libp2ppeer.ID, error) { return f.leader, f.err }

func (f following) Leadership() (raft.Leadership, bool) {
	lead, _ := f.MockCluster.Leadership()
	return lead, false
}

// A node that does not lead auth's database hands every write to the one that
// does, with the caller's token, and what it wrote is there.
func TestAWriteOnAFollowerIsMadeByTheLeader(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	ctx := t.Context()
	p := f.peer(func(c *Config) { c.SignUp = SignUpOpen })
	p.db.group = following{MockCluster: raft.NewMockCluster(), leader: f.s.host.ID()}
	sessions, users := &sessionHandler{p}, &userHandler{p}
	admin := f.adminToken()

	in, err := again(t, sessions.SignUp, req(&authv1.SignUpRequest{Username: "ada", Password: "ada password"}, ""))
	require.NoError(t, err)
	ada := in.Msg.GetSession()
	got, err := f.s.byName(ctx, "ada")
	require.NoError(t, err)
	require.Equal(t, ada.GetUser().GetId(), got.ID)

	f.forge.give("tok", identity("9", "ada"))
	_, err = again(t, sessions.Pasted, req(&authv1.PastedRequest{Provider: f.forge.host, Token: "tok"}, ada.GetAccessToken()))
	require.NoError(t, err)
	ids, err := f.s.linkedUsers(ctx, f.forge.host, "9")
	require.NoError(t, err)
	require.Equal(t, []string{ada.GetUser().GetId()}, ids)

	made, err := again(t, users.CreateUser, req(&authv1.CreateUserRequest{Name: "bot", Capabilities: []authv1.Capability{authv1.Capability_CAPABILITY_APIKEY}}, admin))
	require.NoError(t, err)
	bot := made.Msg.GetId()
	_, err = again(t, users.SetRole, req(&authv1.SetRoleRequest{Id: bot, Role: authv1.Role_ROLE_ADMIN}, admin))
	require.NoError(t, err)
	_, err = again(t, users.SetDisabled, req(&authv1.SetDisabledRequest{Id: bot, Disabled: true}, admin))
	require.NoError(t, err)
	u, err := f.s.user(ctx, bot)
	require.NoError(t, err)
	require.Equal(t, roleAdmin, u.Role)
	require.True(t, u.Disabled)

	_, err = again(t, users.SetPassword, req(&authv1.SetPasswordRequest{Password: "another password"}, ada.GetAccessToken()))
	require.NoError(t, err)
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "ada", Password: "another password"}, ""))
	require.NoError(t, err)

	tok, err := again(t, users.CreateToken, req(&authv1.CreateTokenRequest{Name: "ci"}, ada.GetAccessToken()))
	require.NoError(t, err)
	_, err = f.identity().Verify(ctx, req(&authv1.VerifyRequest{Token: tok.Msg.GetSecret()}, ""))
	require.NoError(t, err)
	_, err = again(t, users.RevokeToken, req(&authv1.RevokeTokenRequest{Id: tok.Msg.GetId()}, ada.GetAccessToken()))
	require.NoError(t, err)
	_, err = f.identity().Verify(ctx, req(&authv1.VerifyRequest{Token: tok.Msg.GetSecret()}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))

	inv, err := again(t, users.CreateInvite, req(&authv1.CreateInviteRequest{Note: "on the leader"}, admin))
	require.NoError(t, err)
	listed, err := f.s.listInvites(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	_, err = again(t, users.DeleteInvite, req(&authv1.UserRequest{Id: inv.Msg.GetId()}, admin))
	require.NoError(t, err)
	listed, err = f.s.listInvites(ctx)
	require.NoError(t, err)
	require.Empty(t, listed)

	_, err = again(t, users.DeleteUser, req(&authv1.UserRequest{Id: bot}, admin))
	require.NoError(t, err)
	_, err = f.s.user(ctx, bot)
	require.ErrorIs(t, err, ErrNotFound)

	_, err = again(t, sessions.Logout, req(&authv1.LogoutRequest{}, ada.GetAccessToken()))
	require.NoError(t, err)
	_, err = f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, ada.GetAccessToken()))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))

	// A refusal on the leader is the caller's answer.
	_, err = again(t, users.CreateInvite, req(&authv1.CreateInviteRequest{}, ada.GetAccessToken()))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
}

// A write that cannot reach the leader is refused as unavailable, to be retried,
// and one already handed on is never handed on again.
func TestAWriteWithNoLeaderToReachIsUnavailable(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	p := f.peer()
	signUp := func() error {
		_, err := (&sessionHandler{p}).SignUp(ctx, req(&authv1.SignUpRequest{Username: "ada", Password: "ada password"}, ""))
		return err
	}

	p.db.group = following{MockCluster: raft.NewMockCluster(), err: errors.New("electing")}
	require.Equal(t, connect.CodeUnavailable, code(t, signUp()))
	require.ErrorIs(t, signUp(), raftsql.ErrNoLeader)

	p.db.group = following{MockCluster: raft.NewMockCluster(), leader: "not a peer id"}
	require.Equal(t, connect.CodeUnavailable, code(t, signUp()))

	p.db.group = following{MockCluster: raft.NewMockCluster(), leader: f.s.host.ID()}
	sent := req(&authv1.SignUpRequest{Username: "ada", Password: "ada password"}, "")
	sent.Header().Set(raftsql.SentHeader, "1")
	_, err := (&sessionHandler{p}).SignUp(ctx, sent)
	require.Equal(t, connect.CodeUnavailable, code(t, err))
	require.ErrorIs(t, err, raftsql.ErrMoving)
	_, err = f.s.byName(ctx, "ada")
	require.ErrorIs(t, err, ErrNotFound)
}
