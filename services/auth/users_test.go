package auth

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	logging "github.com/ipfs/go-log/v2"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/orgs"
)

// observeLogs has s write where the test reads.
func observeLogs(s *Service) *observer.ObservedLogs {
	core, logs := observer.New(zapcore.DebugLevel)
	s.log = &logging.ZapEventLogger{SugaredLogger: *zap.New(core).Sugar()}
	return logs
}

func requireOneLog(t *testing.T, logs *observer.ObservedLogs, level zapcore.Level, want ...string) string {
	t.Helper()
	all := logs.TakeAll()
	require.Len(t, all, 1)
	require.Equal(t, level, all[0].Level)
	for _, w := range want {
		require.Contains(t, all[0].Message, w)
	}
	return all[0].Message
}

func TestTheAdminWaitsForItsPassword(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	logs := observeLogs(f.s)
	phc, err := f.cloud.Get(ctx, AdminSecret)
	require.NoError(t, err)
	require.NoError(t, f.cloud.Delete(ctx, AdminSecret))
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.Equal(t, connect.CodeNotFound, code(t, err))
	require.ErrorContains(t, err, "the admin has no password")
	requireOneLog(t, logs, zapcore.WarnLevel, "genesis.yaml gave auth no admin password", AdminSecret)

	require.NoError(t, rpctest.Sent(t, func() error { return f.cloud.Set(ctx, AdminSecret, []byte("plaintext")) }))
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.Equal(t, connect.CodeFailedPrecondition, code(t, err))
	require.ErrorContains(t, err, "is not a hash")
	require.NotContains(t, requireOneLog(t, logs, zapcore.ErrorLevel, "is not a password hash", AdminSecret), "plaintext")

	require.NoError(t, rpctest.Sent(t, func() error { return f.cloud.Set(ctx, AdminSecret, phc) }))
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "root", Password: "wrong password"}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	require.Zero(t, logs.Len())
	_, err = again(t, f.sessions().Login, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.NoError(t, err)
	require.Zero(t, logs.Len())

	// With the keyring out, a node holding the key the password is sealed under still
	// signs the admin in; one holding none cannot open it. The cloud's secrets are
	// off the genesis ring first, so the node joining has none to move, which would
	// leave it holding a key.
	require.Eventually(t, func() bool {
		return f.s.secrets.Rotate(ctx) == nil && f.s.secrets.Transient() == 0
	}, 30*time.Second, 20*time.Millisecond, "the cloud's secrets never left the genesis ring")
	p := f.peer()
	peerLogs := observeLogs(p)
	f.outage()
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.NoError(t, err)
	_, err = (&sessionHandler{p}).Login(ctx, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.Equal(t, connect.CodeUnavailable, code(t, err))
	require.ErrorContains(t, err, "the admin cannot sign in until its password can be read")
	requireOneLog(t, peerLogs, zapcore.ErrorLevel, "admin login refused: reading", AdminSecret)
}

func TestBuiltinAdminLogsInAndIsNeverStored(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()

	resp, err := again(t, f.sessions().Login, req(&authv1.LoginRequest{Name: "ROOT", Password: f.adminP}, ""))
	require.NoError(t, err)
	sess := resp.Msg.GetSession()
	require.Equal(t, AdminID, sess.GetUser().GetId())
	require.True(t, sess.GetUser().GetBuiltin())
	require.Equal(t, authv1.Role_ROLE_ADMIN, sess.GetUser().GetRole())
	require.Equal(t, f.now.Add(DefaultAccessTTL).Unix(), sess.GetAccessExpiresUnix())

	// Nothing about the admin is a row: its sign-in wrote nothing at all.
	made, err := f.s.tables.Made(ctx)
	require.NoError(t, err)
	require.False(t, made)

	// Wrong password, unknown name: the same refusal.
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "root", Password: "wrong password"}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err2 := f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "nobody", Password: "wrong password"}, ""))
	require.Equal(t, err.Error(), err2.Error())

	// Whoami answers for the token.
	who, err := f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, sess.GetAccessToken()))
	require.NoError(t, err)
	require.Equal(t, "root", who.Msg.GetName())

	// The admin is not managed through the API.
	for _, call := range []func() error{
		func() error {
			_, err := f.users().SetRole(ctx, req(&authv1.SetRoleRequest{Id: AdminID}, sess.GetAccessToken()))
			return err
		},
		func() error {
			_, err := f.users().SetDisabled(ctx, req(&authv1.SetDisabledRequest{Id: AdminID, Disabled: true}, sess.GetAccessToken()))
			return err
		},
		func() error {
			_, err := f.users().DeleteUser(ctx, req(&authv1.UserRequest{Id: AdminID}, sess.GetAccessToken()))
			return err
		},
		func() error {
			_, err := f.users().SetPassword(ctx, req(&authv1.SetPasswordRequest{Password: "a new password"}, sess.GetAccessToken()))
			return err
		},
		func() error {
			_, err := f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{Name: "ci"}, sess.GetAccessToken()))
			return err
		},
	} {
		require.Error(t, call())
	}
}

// The admin may sign in as soon as auth starts, before its keyring answers and so
// before genesis.yaml's secrets are kept: the read waits for them, rather than
// answering that there is no password.
func TestTheAdminSignsInOnceGenesisIsKept(t *testing.T) {
	f := unstarted(t)
	f.startAuth()
	done := make(chan error, 1)
	go func() {
		_, err := again(t, f.sessions().Login, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
		done <- err
	}()
	select {
	case err := <-done:
		require.Failf(t, "answered before the admin's password was kept", "%v", err)
	case <-time.After(200 * time.Millisecond):
	}
	f.startRing()
	require.NoError(t, <-done)
}

func TestDisabledAdmin(t *testing.T) {
	f := newFx(t)
	tok := f.adminToken()
	f.s.cfg.Admin.Disabled = true
	_, err := f.sessions().Login(t.Context(), req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	// A token it already holds stops verifying too.
	_, err = f.sessions().Whoami(t.Context(), req(&authv1.WhoamiRequest{}, tok))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
}

func TestLocalUsers(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	admin := f.adminToken()

	u, tok := f.local("ci-bot", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_LOGIN, authv1.Capability_CAPABILITY_APIKEY)
	require.Equal(t, "ci-bot", u.GetName())
	require.ElementsMatch(t, []authv1.Capability{authv1.Capability_CAPABILITY_LOGIN, authv1.Capability_CAPABILITY_APIKEY}, u.GetCapabilities())

	// The stored hash is peppered and names the cloud's pepper.
	h, err := f.s.passwordOf(ctx, u.GetId())
	require.NoError(t, err)
	pepperID, _, err := f.s.keys.Pepper(ctx)
	require.NoError(t, err)
	require.Equal(t, pepperID, h.Pepper)
	require.Equal(t, cheap, h.Params)

	// A user is not an admin.
	_, err = f.users().ListUsers(ctx, req(&authv1.ListUsersRequest{}, tok))
	require.Equal(t, connect.CodePermissionDenied, code(t, err))

	// Names are unique, case-insensitively, and the admin's is taken.
	for _, name := range []string{"CI-BOT", "root"} {
		_, err = f.users().CreateUser(ctx, req(&authv1.CreateUserRequest{Name: name, Capabilities: []authv1.Capability{authv1.Capability_CAPABILITY_APIKEY}}, admin))
		require.Equal(t, connect.CodeAlreadyExists, code(t, err), name)
	}
	for _, bad := range []*authv1.CreateUserRequest{
		{Name: "Bad Name", Capabilities: []authv1.Capability{authv1.Capability_CAPABILITY_APIKEY}},
		{Name: "nocaps"},
		{Name: "weird", Capabilities: []authv1.Capability{9}},
		{Name: "shortpw", Capabilities: []authv1.Capability{authv1.Capability_CAPABILITY_LOGIN}, Password: "short"},
		{Name: "machine", Capabilities: []authv1.Capability{authv1.Capability_CAPABILITY_APIKEY}, Password: "no password here"},
		{Name: "mail", Email: "a/b@x", Capabilities: []authv1.Capability{authv1.Capability_CAPABILITY_APIKEY}},
	} {
		_, err = f.users().CreateUser(ctx, req(bad, admin))
		require.Equal(t, connect.CodeInvalidArgument, code(t, err), bad.GetName())
	}

	// A machine account cannot log in with a password.
	m, _ := f.local("machine", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_APIKEY)
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "machine", Password: "anything at all"}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = f.users().SetPassword(ctx, req(&authv1.SetPasswordRequest{Id: m.GetId(), Password: "a new password"}, admin))
	require.Equal(t, connect.CodeFailedPrecondition, code(t, err))

	// A user changes their own password; the old one stops working.
	_, err = f.users().SetPassword(ctx, req(&authv1.SetPasswordRequest{Password: "a brand new password"}, tok))
	require.NoError(t, err)
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "ci-bot", Password: "ci-bot password"}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "ci-bot", Password: "a brand new password"}, ""))
	require.NoError(t, err)
	// But not someone else's.
	_, err = f.users().SetPassword(ctx, req(&authv1.SetPasswordRequest{Id: m.GetId(), Password: "a new password"}, tok))
	require.Equal(t, connect.CodePermissionDenied, code(t, err))

	// Promotion is read at verification: the same token is an admin's now.
	_, err = f.users().SetRole(ctx, req(&authv1.SetRoleRequest{Id: u.GetId(), Role: authv1.Role_ROLE_ADMIN}, admin))
	require.NoError(t, err)
	list, err := f.users().ListUsers(ctx, req(&authv1.ListUsersRequest{}, tok))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetUsers(), 3)

	// Disabling takes effect at once, on the token already issued.
	_, err = f.users().SetDisabled(ctx, req(&authv1.SetDisabledRequest{Id: u.GetId(), Disabled: true}, admin))
	require.NoError(t, err)
	_, err = f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, tok))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "ci-bot", Password: "a brand new password"}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = f.users().SetDisabled(ctx, req(&authv1.SetDisabledRequest{Id: u.GetId(), Disabled: false}, admin))
	require.NoError(t, err)
	_, err = f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, tok))
	require.NoError(t, err)

	// Deleting frees the name.
	_, err = f.users().DeleteUser(ctx, req(&authv1.UserRequest{Id: u.GetId()}, admin))
	require.NoError(t, err)
	_, err = f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, tok))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	f.local("ci-bot", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_APIKEY)

	for _, id := range []string{"nope", "a/b", u.GetId()} {
		_, err = f.users().SetRole(ctx, req(&authv1.SetRoleRequest{Id: id}, admin))
		require.Equal(t, connect.CodeNotFound, code(t, err), id)
	}
}

// A username is a name in the namespace orgs share: one an org holds
// is taken, and an account's personal org holds its own.
func TestAUsernameSharesTheOrgsNamespace(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	admin := f.adminToken()
	owner, _ := f.local("owner", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_LOGIN)
	_, err := f.s.orgs.CreateOrg(ctx, owner.GetId(), "acme")
	require.NoError(t, err)
	_, err = f.users().CreateUser(ctx, req(&authv1.CreateUserRequest{Name: "ACME", Capabilities: []authv1.Capability{authv1.Capability_CAPABILITY_APIKEY}}, admin))
	require.Equal(t, connect.CodeAlreadyExists, code(t, err))
	_, err = f.s.orgs.CreateOrg(ctx, owner.GetId(), "owner")
	require.ErrorIs(t, err, orgs.ErrTaken)

	// Nor does a failed account leave its org behind.
	var n int
	require.NoError(t, f.s.tables.QueryRow(ctx, `SELECT count(*) FROM orgs WHERE name = 'acme'`).Scan(&n))
	require.Equal(t, 1, n)
}

func TestAPITokens(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	admin := f.adminToken()
	_, tok := f.local("dev", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_LOGIN, authv1.Capability_CAPABILITY_APIKEY)
	machine, _ := f.local("robot", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_APIKEY)

	made, err := f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{Name: "laptop", TtlSeconds: 3600}, tok))
	require.NoError(t, err)
	secret := made.Msg.GetSecret()
	require.Regexp(t, `^tau_[0-9a-f]{24}_`, secret)

	// Only the digest is stored.
	var sum []byte
	require.NoError(t, f.s.tables.QueryRow(ctx, `SELECT sum FROM api_keys WHERE id = ?`, made.Msg.GetId()).Scan(&sum))
	require.NotContains(t, string(sum), secret)

	who, err := f.identity().Verify(ctx, req(&authv1.VerifyRequest{Token: secret}, ""))
	require.NoError(t, err)
	require.Equal(t, "dev", who.Msg.GetUser().GetName())
	require.Equal(t, made.Msg.GetId(), who.Msg.GetTokenId())

	// A token for a machine account, made by an admin.
	robot, err := f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{Name: "ci", User: machine.GetId()}, admin))
	require.NoError(t, err)
	_, err = f.identity().Verify(ctx, req(&authv1.VerifyRequest{Token: robot.Msg.GetSecret()}, ""))
	require.NoError(t, err)
	// A user cannot mint one for someone else.
	_, err = f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{User: machine.GetId()}, tok))
	require.Equal(t, connect.CodePermissionDenied, code(t, err))
	_, err = f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{User: "nope"}, admin))
	require.Equal(t, connect.CodeNotFound, code(t, err))

	// Listing: own, and an admin's view of another's; not a user's.
	list, err := f.users().ListTokens(ctx, req(&authv1.ListTokensRequest{}, tok))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetTokens(), 1)
	require.Empty(t, list.Msg.GetTokens()[0].GetSecret())
	list, err = f.users().ListTokens(ctx, req(&authv1.ListTokensRequest{User: machine.GetId()}, admin))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetTokens(), 1)
	_, err = f.users().ListTokens(ctx, req(&authv1.ListTokensRequest{User: machine.GetId()}, tok))
	require.Equal(t, connect.CodePermissionDenied, code(t, err))

	// A forged secret with a real id does not verify; nor does garbage.
	forged := secret[:len("tau_")+apiKeyIDLen+1] + "AAAA"
	for _, bad := range []string{forged, "tau_short", "tau_zzzzzzzzzzzzzzzzzzzzzzzz_x", "tau_000000000000000000000000_x"} {
		_, err = f.identity().Verify(ctx, req(&authv1.VerifyRequest{Token: bad}, ""))
		require.Equal(t, connect.CodeUnauthenticated, code(t, err), bad)
	}

	// Revoking: a user may not revoke another's token, but their own.
	_, err = f.users().RevokeToken(ctx, req(&authv1.RevokeTokenRequest{Id: robot.Msg.GetId()}, tok))
	require.Equal(t, connect.CodeNotFound, code(t, err))
	_, err = f.users().RevokeToken(ctx, req(&authv1.RevokeTokenRequest{Id: "nope"}, tok))
	require.Equal(t, connect.CodeNotFound, code(t, err))
	_, err = f.users().RevokeToken(ctx, req(&authv1.RevokeTokenRequest{Id: made.Msg.GetId()}, tok))
	require.NoError(t, err)
	_, err = f.identity().Verify(ctx, req(&authv1.VerifyRequest{Token: secret}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	list, err = f.users().ListTokens(ctx, req(&authv1.ListTokensRequest{}, tok))
	require.NoError(t, err)
	require.Empty(t, list.Msg.GetTokens())

	// Expiry.
	short, err := f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{Name: "short", TtlSeconds: 60}, tok))
	require.NoError(t, err)
	require.Equal(t, f.now.Add(time.Minute).Unix(), short.Msg.GetExpiresUnix())
	f.now = f.now.Add(time.Minute)
	_, err = f.identity().Verify(ctx, req(&authv1.VerifyRequest{Token: short.Msg.GetSecret()}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))

	_, err = f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{Name: string(make([]byte, 129))}, tok))
	require.Equal(t, connect.CodeInvalidArgument, code(t, err))

	// A login-only local user may not hold API tokens.
	_, loginOnly := f.local("human", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_LOGIN)
	_, err = f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{Name: "x"}, loginOnly))
	require.Equal(t, connect.CodePermissionDenied, code(t, err))
}

func TestRefreshAndLogout(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	f.local("dev", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_LOGIN)
	in, err := f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "dev", Password: "dev password"}, ""))
	require.NoError(t, err)
	sess := in.Msg.GetSession()
	require.Equal(t, f.now.Add(DefaultRefreshTTL).Unix(), sess.GetRefreshExpiresUnix())

	// The access token expires; the refresh token renews it.
	f.now = f.now.Add(DefaultAccessTTL + time.Minute)
	_, err = f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, sess.GetAccessToken()))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	re, err := f.sessions().Refresh(ctx, req(&authv1.RefreshRequest{RefreshToken: sess.GetRefreshToken()}, ""))
	require.NoError(t, err)
	fresh := re.Msg.GetSession()
	require.Equal(t, sess.GetRefreshToken(), fresh.GetRefreshToken(), "a refresh token is not rotated")
	_, err = f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, fresh.GetAccessToken()))
	require.NoError(t, err)

	for _, bad := range []string{"", "nope", "taur_unknown"} {
		_, err = f.sessions().Refresh(ctx, req(&authv1.RefreshRequest{RefreshToken: bad}, ""))
		require.Equal(t, connect.CodeUnauthenticated, code(t, err), bad)
	}

	// Logout revokes the refresh token and the access token it carries.
	_, err = f.sessions().Logout(ctx, req(&authv1.LogoutRequest{RefreshToken: sess.GetRefreshToken()}, fresh.GetAccessToken()))
	require.NoError(t, err)
	_, err = f.sessions().Refresh(ctx, req(&authv1.RefreshRequest{RefreshToken: sess.GetRefreshToken()}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, fresh.GetAccessToken()))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	// Logging out twice, or an unknown token, is not an error.
	_, err = f.sessions().Logout(ctx, req(&authv1.LogoutRequest{RefreshToken: "taur_unknown"}, ""))
	require.NoError(t, err)

	// A refresh token outlives nothing past its expiry.
	in, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "dev", Password: "dev password"}, ""))
	require.NoError(t, err)
	f.now = f.now.Add(DefaultRefreshTTL)
	_, err = f.sessions().Refresh(ctx, req(&authv1.RefreshRequest{RefreshToken: in.Msg.GetSession().GetRefreshToken()}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
}

func TestTokensVerifyAcrossNodes(t *testing.T) {
	f := newFx(t)
	tok := f.adminToken()
	other := f.peer()
	who, err := again(t, (&sessionHandler{other}).Whoami, req(&authv1.WhoamiRequest{}, tok))
	require.NoError(t, err)
	require.Equal(t, AdminID, who.Msg.GetId())

	// And the other node signs with the same key, the cloud's.
	resp, err := again(t, (&sessionHandler{other}).Login, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.NoError(t, err)
	k1, err := f.s.keys.Signer(t.Context())
	require.NoError(t, err)
	k2, err := other.keys.Signer(t.Context())
	require.NoError(t, err)
	require.Equal(t, k1.KeyID(), k2.KeyID())
	_, err = f.sessions().Whoami(t.Context(), req(&authv1.WhoamiRequest{}, resp.Msg.GetSession().GetAccessToken()))
	require.NoError(t, err)

	// A token from another cloud does not verify here.
	elsewhere := f.peer(func(c *Config) { c.Issuer = "tau:elsewhere" })
	foreign, err := again(t, (&sessionHandler{elsewhere}).Login, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.NoError(t, err)
	_, err = f.sessions().Whoami(t.Context(), req(&authv1.WhoamiRequest{}, foreign.Msg.GetSession().GetAccessToken()))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
}

func TestInvites(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	admin := f.adminToken()
	_, nonAdmin := f.local("dev", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_LOGIN)

	_, err := f.users().CreateInvite(ctx, req(&authv1.CreateInviteRequest{}, nonAdmin))
	require.Equal(t, connect.CodePermissionDenied, code(t, err))
	_, err = f.users().CreateInvite(ctx, req(&authv1.CreateInviteRequest{Note: string(make([]byte, 257))}, admin))
	require.Equal(t, connect.CodeInvalidArgument, code(t, err))

	inv, err := f.users().CreateInvite(ctx, req(&authv1.CreateInviteRequest{Role: authv1.Role_ROLE_ADMIN, Note: "for alice"}, admin))
	require.NoError(t, err)
	require.NotEmpty(t, inv.Msg.GetCode())
	require.Equal(t, f.now.Add(DefaultInviteTTL).Unix(), inv.Msg.GetExpiresUnix())

	list, err := f.users().ListInvites(ctx, req(&authv1.Empty{}, admin))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetInvites(), 1)
	require.Empty(t, list.Msg.GetInvites()[0].GetCode(), "a code is shown once")
	require.Equal(t, "for alice", list.Msg.GetInvites()[0].GetNote())

	// Redeemed by a sign-up: the new user has the invite's role.
	signUp := func(name, invite string) (*connect.Response[authv1.SignedIn], error) {
		return f.sessions().SignUp(ctx, req(&authv1.SignUpRequest{Username: name, Password: name + " password", Invite: invite}, ""))
	}
	in, err := signUp("alice", inv.Msg.GetCode())
	require.NoError(t, err)
	require.Equal(t, authv1.Role_ROLE_ADMIN, in.Msg.GetSession().GetUser().GetRole())

	// Used once, it admits no one else; nor does no invite, or a made-up one.
	for _, c := range []string{inv.Msg.GetCode(), "", "made-up"} {
		_, err = signUp("bob", c)
		require.Equal(t, connect.CodePermissionDenied, code(t, err), c)
	}
	_, err = f.s.byName(ctx, "bob")
	require.ErrorIs(t, err, ErrNotFound, "a refused sign-up left an account")

	// An expired invite is refused; a deleted one too.
	inv2, err := f.users().CreateInvite(ctx, req(&authv1.CreateInviteRequest{TtlSeconds: 60}, admin))
	require.NoError(t, err)
	f.now = f.now.Add(time.Minute)
	_, err = signUp("bob", inv2.Msg.GetCode())
	require.Equal(t, connect.CodePermissionDenied, code(t, err))
	admin = f.adminToken()
	inv3, err := f.users().CreateInvite(ctx, req(&authv1.CreateInviteRequest{}, admin))
	require.NoError(t, err)
	_, err = f.users().DeleteInvite(ctx, req(&authv1.UserRequest{Id: inv3.Msg.GetId()}, admin))
	require.NoError(t, err)
	_, err = signUp("bob", inv3.Msg.GetCode())
	require.Equal(t, connect.CodePermissionDenied, code(t, err))
	_, err = f.users().ListInvites(ctx, req(&authv1.Empty{}, nonAdmin))
	require.Error(t, err)
	_, err = f.users().DeleteInvite(ctx, req(&authv1.UserRequest{}, nonAdmin))
	require.Error(t, err)
}

func TestAKeyringOutageIsUnavailableToANodeHoldingNoKey(t *testing.T) {
	f := newFx(t)
	p := f.peer()
	f.outage()
	_, err := (&sessionHandler{p}).Login(t.Context(), req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.Equal(t, connect.CodeUnavailable, code(t, err))
	_, err = (&userHandler{p}).CreateUser(t.Context(), req(&authv1.CreateUserRequest{}, "x"))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
}

func TestCallerNeedsABearer(t *testing.T) {
	f := newFx(t)
	_, err := f.sessions().Whoami(t.Context(), req(&authv1.WhoamiRequest{}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = f.sessions().Whoami(t.Context(), req(&authv1.WhoamiRequest{}, "garbage"))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
}

// refusedSignUp is a sign-up refused with code.
type refusedSignUp struct {
	name, pw, email string
	code            connect.Code
}

// Every account starts at a sign-up with a username and a password; its email is
// optional.
func TestSignUp(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	ctx := t.Context()
	signUp := func(name, pw, email string) (*connect.Response[authv1.SignedIn], error) {
		return again(t, f.sessions().SignUp, req(&authv1.SignUpRequest{Username: name, Password: pw, Email: email}, ""))
	}

	in, err := signUp("Ada", "ada password", " Ada@Example.com ")
	require.NoError(t, err)
	ada := in.Msg.GetSession().GetUser()
	require.Equal(t, "ada", ada.GetName())
	require.Equal(t, "ada@example.com", ada.GetEmail())
	require.Equal(t, authv1.Role_ROLE_USER, ada.GetRole())
	require.ElementsMatch(t, []authv1.Capability{authv1.Capability_CAPABILITY_LOGIN, authv1.Capability_CAPABILITY_APIKEY}, ada.GetCapabilities())
	_, err = f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, in.Msg.GetSession().GetAccessToken()))
	require.NoError(t, err)
	_, err = f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "ada", Password: "ada password"}, ""))
	require.NoError(t, err)
	personal, err := f.s.orgs.Orgs(ctx, ada.GetId())
	require.NoError(t, err)
	require.Len(t, personal, 1)
	require.Equal(t, "ada", personal[0].Name)

	// No email is fine, for any number of accounts.
	for _, name := range []string{"bob", "carol"} {
		_, err = signUp(name, name+" password", "")
		require.NoError(t, err, name)
	}

	for _, refused := range []refusedSignUp{
		{"dave", "", "", connect.CodeInvalidArgument},
		{"dave", "short", "", connect.CodeInvalidArgument},
		{"Bad Name", "dave password", "", connect.CodeInvalidArgument},
		{"dave", "dave password", "a/b@x", connect.CodeInvalidArgument},
		{"ADA", "dave password", "", connect.CodeAlreadyExists},
		{"root", "dave password", "", connect.CodeAlreadyExists},
		{"dave", "dave password", "ADA@example.com", connect.CodeAlreadyExists},
	} {
		_, err = signUp(refused.name, refused.pw, refused.email)
		require.Equal(t, refused.code, code(t, err), "%+v", refused)
	}
	_, err = f.s.byName(ctx, "dave")
	require.ErrorIs(t, err, ErrNotFound, "a refused sign-up left an account")
}
