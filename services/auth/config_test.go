package auth

import (
	"testing"
	"time"

	sqlsyncv1 "github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/auth/password"
)

func TestConfigDefaultsAndRefusals(t *testing.T) {
	phc, err := HashAdminPassword("long enough")
	require.NoError(t, err)
	h, err := password.Parse(phc)
	require.NoError(t, err)
	require.Equal(t, password.Default, h.Params)
	_, err = HashAdminPassword("short")
	require.Error(t, err)

	c := Config{Issuer: "tau:x"}
	require.NoError(t, c.defaults())
	require.Equal(t, SignUpInvite, c.SignUp)
	require.Equal(t, DefaultAccessTTL, c.AccessTTL)
	require.Equal(t, DefaultRefreshTTL, c.RefreshTTL)
	require.Equal(t, DefaultInviteTTL, c.InviteTTL)
	require.Equal(t, password.Default, c.Params)

	ok := Config{Issuer: "tau:x", SignUp: SignUpOpen, Admin: Admin{Name: "root"},
		Redirects: []string{"https://console.example/cb", "http://127.0.0.1:8080/cb"},
		Forges:    []ForgeApp{{Host: "github.com", ClientID: "a"}},
		OIDC:      []OIDCProvider{{Name: "corp", Issuer: "https://idp", ClientID: "b"}}}
	require.NoError(t, ok.defaults())

	for name, bad := range map[string]Config{
		"no issuer":       {},
		"sign-up":         {Issuer: "x", SignUp: "sometimes"},
		"redirect scheme": {Issuer: "x", Redirects: []string{"http://console.example/cb"}},
		"redirect frag":   {Issuer: "x", Redirects: []string{"https://console.example/cb#x"}},
		"redirect parse":  {Issuer: "x", Redirects: []string{"::"}},
		"forge":           {Issuer: "x", Forges: []ForgeApp{{Host: "github.com"}}},
		"oidc":            {Issuer: "x", OIDC: []OIDCProvider{{Name: "corp"}}},
		"duplicate": {Issuer: "x", Forges: []ForgeApp{{Host: "corp", ClientID: "a"}},
			OIDC: []OIDCProvider{{Name: "corp", Issuer: "https://idp", ClientID: "b"}}},
	} {
		require.Error(t, bad.defaults(), name)
	}
}

// Start refuses a config it could not serve rather than start half of it.
func TestStartRefusesAConfigItCannotServe(t *testing.T) {
	for name, cfg := range map[string]hostConfig{
		"a forge app no forge serves": {Auth: Config{Forges: []ForgeApp{{Host: "nobody.example", ClientID: "c"}}}},
		"a sign-up mode":              {Auth: Config{SignUp: "sometimes"}},
	} {
		n := newNode(t, peertest.Net(t), shared{})
		n.auth = cfg
		require.Error(t, refusal(t, n), name)
	}
}

func TestUsersIdentityAdmits(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	admit := func(c *authv1.Caller) *authv1.Admission {
		t.Helper()
		resp, err := f.identity().Admit(ctx, req(c, ""))
		require.NoError(t, err)
		return resp.Msg
	}

	// A stranger on an invite-only cloud.
	a := admit(&authv1.Caller{Forge: f.forge.host, Subject: "42", Login: "alice"})
	require.False(t, a.GetAdmitted())
	require.Contains(t, a.GetReason(), "sign in")

	// A caller carrying a valid tau token is a user, whatever forge account.
	a = admit(&authv1.Caller{Forge: f.forge.host, Subject: "42", Token: f.adminToken()})
	require.True(t, a.GetAdmitted())

	// A bad token is a refusal with a reason, not an error.
	a = admit(&authv1.Caller{Forge: f.forge.host, Subject: "42", Token: "garbage"})
	require.False(t, a.GetAdmitted())
	require.Contains(t, a.GetReason(), "sign in again")

	// A forge identity linked to a user is admitted without a tau token.
	f.forge.give("tok", identity("42", "alice"))
	f.linkedAccount("alice", "tok")
	require.True(t, admit(&authv1.Caller{Forge: f.forge.host, Subject: "42"}).GetAdmitted())

	// Open sign-up admits anyone the forge vouched for.
	f.s.cfg.SignUp = SignUpOpen
	require.True(t, admit(&authv1.Caller{Forge: f.forge.host, Subject: "99"}).GetAdmitted())

	// A database that cannot answer is an error, never a refusal.
	f.s.cfg.SignUp = SignUpInvite
	f.dbOutage()
	_, err := f.identity().Admit(ctx, req(&authv1.Caller{Forge: f.forge.host, Subject: "77"}, ""))
	require.Error(t, err)
	_, err = f.identity().Admit(ctx, req(&authv1.Caller{Forge: f.forge.host, Subject: "77", Token: "tau_000000000000000000000000_x"}, ""))
	require.Error(t, err)

	got, err := AdmitAll{}.Admit(ctx, Caller{})
	require.NoError(t, err)
	require.True(t, got.Admitted)
}

// failing is a kvdb that stops answering when told to.
// What auth keeps fails as the store it is kept in fails: an error, never an
// answer made up from nothing.
func TestStoreOutagesAreErrors(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	ctx := t.Context()
	admin := f.adminToken()
	u, tok := f.local("dev", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_LOGIN, authv1.Capability_CAPABILITY_APIKEY)
	api, err := f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{Name: "x"}, tok))
	require.NoError(t, err)
	inv, err := f.users().CreateInvite(ctx, req(&authv1.CreateInviteRequest{}, admin))
	require.NoError(t, err)
	f.forge.give("tok", identity("5", "eve"))
	f.linkedAccount("eve", "tok")
	other := f.peer()
	elsewhere, err := again(t, (&sessionHandler{other}).Login, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.NoError(t, err)
	// The cloud's secrets are off the genesis ring before late joins, so its first
	// rotation pass has none to move, which would leave it holding the key.
	require.Eventually(t, func() bool {
		return f.s.secrets.Rotate(ctx) == nil && f.s.secrets.Transient() == 0
	}, 30*time.Second, 20*time.Millisecond, "the cloud's secrets never left the genesis ring")
	late := f.peer()

	// A node that may not write auth's database yet answers its reads, and refuses
	// its writes: here, one restored from a snapshot its database does not hold.
	group := f.s.db.Group().(*raft.MockCluster)
	behind, err := (&sqlsyncv1.Frontier{Sites: map[string]uint64{"a site it has not heard from": 1}}).MarshalVT()
	require.NoError(t, err)
	require.NoError(t, group.Restore(behind))
	for name, call := range map[string]func() error{
		"whoami":     func() error { _, err := f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, tok)); return err },
		"list users": func() error { _, err := f.users().ListUsers(ctx, req(&authv1.ListUsersRequest{}, admin)); return err },
	} {
		require.NoError(t, call(), name)
	}
	for name, call := range map[string]func() error{
		"create": func() error {
			_, err := f.s.create(ctx, newUser{Name: "new", Email: "n@x", Role: roleAdmin})
			return err
		},
		"set role": func() error {
			_, err := f.users().SetRole(ctx, req(&authv1.SetRoleRequest{Id: u.GetId(), Role: authv1.Role_ROLE_ADMIN}, admin))
			return err
		},
		"set disabled": func() error {
			_, err := f.users().SetDisabled(ctx, req(&authv1.SetDisabledRequest{Id: u.GetId(), Disabled: true}, admin))
			return err
		},
		"delete user": func() error {
			_, err := f.users().DeleteUser(ctx, req(&authv1.UserRequest{Id: u.GetId()}, admin))
			return err
		},
		"set password": func() error {
			_, err := f.users().SetPassword(ctx, req(&authv1.SetPasswordRequest{Password: "another password"}, tok))
			return err
		},
		"create invite": func() error {
			_, err := f.users().CreateInvite(ctx, req(&authv1.CreateInviteRequest{}, admin))
			return err
		},
		"delete invite": func() error {
			_, err := f.users().DeleteInvite(ctx, req(&authv1.UserRequest{Id: inv.Msg.GetId()}, admin))
			return err
		},
		"create token": func() error {
			_, err := f.users().CreateToken(ctx, req(&authv1.CreateTokenRequest{}, tok))
			return err
		},
		"revoke token": func() error {
			_, err := f.users().RevokeToken(ctx, req(&authv1.RevokeTokenRequest{Id: api.Msg.GetId()}, tok))
			return err
		},
		"sign up": func() error {
			_, err := f.sessions().SignUp(ctx, req(&authv1.SignUpRequest{Username: "late", Password: "late password"}, ""))
			return err
		},
		"logout": func() error {
			_, err := f.sessions().Logout(ctx, req(&authv1.LogoutRequest{}, tok))
			return err
		},
		"link": func() error { return f.s.link(ctx, u.GetId(), "i", "s", "l") },
	} {
		require.Error(t, call(), name)
	}
	require.NoError(t, group.Restore(nil), "restored from a snapshot it holds")

	// Sign-in state is sealed under the cloud's key in the vault: a node that
	// has not read it yet neither seals nor opens while the vault is out, and one
	// that has goes on doing both.
	_, c := binding()
	f.outage()
	for name, call := range map[string]func() error{
		"open a session": func() error {
			_, err := (&sessionHandler{late}).Refresh(ctx, req(&authv1.RefreshRequest{RefreshToken: elsewhere.Msg.GetSession().GetRefreshToken()}, ""))
			return err
		},
		"seal a sign-in": func() error {
			_, err := (&sessionHandler{late}).Authorize(ctx, req(&authv1.AuthorizeRequest{Provider: f.forge.host, RedirectUri: loopback, BindingChallenge: c, Username: "eve"}, ""))
			return err
		},
	} {
		require.Equal(t, connect.CodeUnavailable, code(t, call()), name)
	}
	_, err = f.sessions().Refresh(ctx, req(&authv1.RefreshRequest{RefreshToken: elsewhere.Msg.GetSession().GetRefreshToken()}, ""))
	require.NoError(t, err, "a node that read the key opens another's session")
	_, err = f.sessions().Authorize(ctx, req(&authv1.AuthorizeRequest{Provider: f.forge.host, RedirectUri: loopback, BindingChallenge: c, Username: "eve"}, ""))
	require.NoError(t, err, "a node that read the key seals")

	// Accounts are kept in auth's database.
	f.dbOutage()
	for name, call := range map[string]func() error{
		"login": func() error {
			_, err := f.sessions().Login(ctx, req(&authv1.LoginRequest{Name: "dev", Password: "dev password"}, ""))
			return err
		},
		"whoami": func() error { _, err := f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, tok)); return err },
		"api key": func() error {
			_, err := f.identity().Verify(ctx, req(&authv1.VerifyRequest{Token: api.Msg.GetSecret()}, ""))
			return err
		},
		"pasted": func() error {
			_, err := f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: f.forge.host, Token: "tok", Username: "eve"}, ""))
			return err
		},
		"list users":   func() error { _, err := f.users().ListUsers(ctx, req(&authv1.ListUsersRequest{}, admin)); return err },
		"list invites": func() error { _, err := f.s.listInvites(ctx); return err },
		"list keys":    func() error { _, err := f.s.listAPIKeys(ctx, u.GetId()); return err },
		"revoke key":   func() error { return f.s.revokeAPIKey(ctx, user{ID: u.GetId()}, api.Msg.GetId()) },
		"remove":       func() error { return f.s.remove(ctx, user{ID: u.GetId(), Name: "dev"}) },
		"list":         func() error { _, err := f.s.list(ctx); return err },
		"links":        func() error { _, err := f.s.links(ctx, u.GetId()); return err },
		"create":       func() error { _, err := f.s.create(ctx, newUser{Name: "new"}); return err },
		"by name":      func() error { _, err := f.s.byName(ctx, "dev"); return err },
		"user":         func() error { _, err := f.s.user(ctx, u.GetId()); return err },
	} {
		require.Error(t, call(), name)
	}
}
