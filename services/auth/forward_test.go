package auth

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	"github.com/taubyte/tau/pkg/raft"
)

// following is a member of auth's group that another leads.
type following struct {
	*raft.MockCluster
	leader libp2ppeer.ID
	err    error
}

func (following) IsLeader() bool                   { return false }
func (f following) Leader() (libp2ppeer.ID, error) { return f.leader, f.err }

// A node that does not lead auth's database hands every write to the one that
// does, with the caller's token, and what it wrote is there.
func TestAWriteOnAFollowerIsMadeByTheLeader(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	ctx := t.Context()
	p := f.peer(func(c *Config) { c.SignUp = SignUpOpen })
	p.db.group = following{MockCluster: raft.NewMockCluster(), leader: f.s.host.ID()}
	sessions, users := &sessionHandler{p}, &userHandler{p}
	admin := f.adminToken()

	in, err := sessions.SignUp(ctx, req(&authv2.SignUpRequest{Username: "ada", Password: "ada password"}, ""))
	require.NoError(t, err)
	ada := in.Msg.GetSession()
	got, err := f.s.byName(ctx, "ada")
	require.NoError(t, err)
	require.Equal(t, ada.GetUser().GetId(), got.ID)

	f.forge.give("tok", identity("9", "ada"))
	_, err = sessions.Pasted(ctx, req(&authv2.PastedRequest{Provider: f.forge.host, Token: "tok"}, ada.GetAccessToken()))
	require.NoError(t, err)
	ids, err := f.s.linkedUsers(ctx, f.forge.host, "9")
	require.NoError(t, err)
	require.Equal(t, []string{ada.GetUser().GetId()}, ids)

	made, err := users.CreateUser(ctx, req(&authv2.CreateUserRequest{Name: "bot", Capabilities: []authv2.Capability{authv2.Capability_CAPABILITY_APIKEY}}, admin))
	require.NoError(t, err)
	bot := made.Msg.GetId()
	_, err = users.SetRole(ctx, req(&authv2.SetRoleRequest{Id: bot, Role: authv2.Role_ROLE_ADMIN}, admin))
	require.NoError(t, err)
	_, err = users.SetDisabled(ctx, req(&authv2.SetDisabledRequest{Id: bot, Disabled: true}, admin))
	require.NoError(t, err)
	u, err := f.s.user(ctx, bot)
	require.NoError(t, err)
	require.Equal(t, roleAdmin, u.Role)
	require.True(t, u.Disabled)

	_, err = users.SetPassword(ctx, req(&authv2.SetPasswordRequest{Password: "another password"}, ada.GetAccessToken()))
	require.NoError(t, err)
	_, err = f.sessions().Login(ctx, req(&authv2.LoginRequest{Name: "ada", Password: "another password"}, ""))
	require.NoError(t, err)

	tok, err := users.CreateToken(ctx, req(&authv2.CreateTokenRequest{Name: "ci"}, ada.GetAccessToken()))
	require.NoError(t, err)
	_, err = f.identity().Verify(ctx, req(&authv2.VerifyRequest{Token: tok.Msg.GetSecret()}, ""))
	require.NoError(t, err)
	_, err = users.RevokeToken(ctx, req(&authv2.RevokeTokenRequest{Id: tok.Msg.GetId()}, ada.GetAccessToken()))
	require.NoError(t, err)
	_, err = f.identity().Verify(ctx, req(&authv2.VerifyRequest{Token: tok.Msg.GetSecret()}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))

	inv, err := users.CreateInvite(ctx, req(&authv2.CreateInviteRequest{Note: "on the leader"}, admin))
	require.NoError(t, err)
	listed, err := f.s.listInvites(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	_, err = users.DeleteInvite(ctx, req(&authv2.UserRequest{Id: inv.Msg.GetId()}, admin))
	require.NoError(t, err)
	listed, err = f.s.listInvites(ctx)
	require.NoError(t, err)
	require.Empty(t, listed)

	_, err = users.DeleteUser(ctx, req(&authv2.UserRequest{Id: bot}, admin))
	require.NoError(t, err)
	_, err = f.s.user(ctx, bot)
	require.ErrorIs(t, err, ErrNotFound)

	_, err = sessions.Logout(ctx, req(&authv2.LogoutRequest{}, ada.GetAccessToken()))
	require.NoError(t, err)
	_, err = f.sessions().Whoami(ctx, req(&authv2.WhoamiRequest{}, ada.GetAccessToken()))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))

	// A refusal on the leader is the caller's answer.
	_, err = users.CreateInvite(ctx, req(&authv2.CreateInviteRequest{}, ada.GetAccessToken()))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
}

// A write that cannot reach the leader is refused as unavailable, to be retried,
// and one already handed on is never handed on again.
func TestAWriteWithNoLeaderToReachIsUnavailable(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	p := f.peer()
	signUp := func() error {
		_, err := (&sessionHandler{p}).SignUp(ctx, req(&authv2.SignUpRequest{Username: "ada", Password: "ada password"}, ""))
		return err
	}

	p.db.group = following{MockCluster: raft.NewMockCluster(), err: errors.New("electing")}
	require.Equal(t, connect.CodeUnavailable, code(t, signUp()))
	require.ErrorContains(t, signUp(), errNoLeader.Error())

	p.db.group = following{MockCluster: raft.NewMockCluster(), leader: "not a peer id"}
	require.Equal(t, connect.CodeUnavailable, code(t, signUp()))

	p.db.group = following{MockCluster: raft.NewMockCluster(), leader: f.s.host.ID()}
	sent := req(&authv2.SignUpRequest{Username: "ada", Password: "ada password"}, "")
	sent.Header().Set(sentHeader, "1")
	_, err := (&sessionHandler{p}).SignUp(ctx, sent)
	require.Equal(t, connect.CodeUnavailable, code(t, err))
	require.ErrorContains(t, err, errMoving.Error())
	_, err = f.s.byName(ctx, "ada")
	require.ErrorIs(t, err, ErrNotFound)
}
