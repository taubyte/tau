package auth

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/p2p/peer/peertest"
	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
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
		require.Error(t, New().Start(t.Context(), n), name)
	}
}

func TestUsersIdentityAdmits(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	admit := func(c *authv2.Caller) *authv2.Admission {
		t.Helper()
		resp, err := f.identity().Admit(ctx, req(c, ""))
		require.NoError(t, err)
		return resp.Msg
	}

	// A stranger on an invite-only cloud.
	a := admit(&authv2.Caller{Forge: f.forge.host, Subject: "42", Login: "alice"})
	require.False(t, a.GetAdmitted())
	require.Contains(t, a.GetReason(), "sign in")

	// A caller carrying a valid tau token is a user, whatever forge account.
	a = admit(&authv2.Caller{Forge: f.forge.host, Subject: "42", Token: f.adminToken()})
	require.True(t, a.GetAdmitted())

	// A bad token is a refusal with a reason, not an error.
	a = admit(&authv2.Caller{Forge: f.forge.host, Subject: "42", Token: "garbage"})
	require.False(t, a.GetAdmitted())
	require.Contains(t, a.GetReason(), "sign in again")

	// A forge identity linked to a user is admitted without a tau token.
	f.forge.give("tok", identity("42", "alice"))
	f.linkedAccount("alice", "tok")
	require.True(t, admit(&authv2.Caller{Forge: f.forge.host, Subject: "42"}).GetAdmitted())

	// Open sign-up admits anyone the forge vouched for.
	f.s.cfg.SignUp = SignUpOpen
	require.True(t, admit(&authv2.Caller{Forge: f.forge.host, Subject: "99"}).GetAdmitted())

	// A database that cannot answer is an error, never a refusal.
	f.s.cfg.SignUp = SignUpInvite
	require.NoError(t, f.s.db.db.Close())
	_, err := f.identity().Admit(ctx, req(&authv2.Caller{Forge: f.forge.host, Subject: "77"}, ""))
	require.Error(t, err)
	_, err = f.identity().Admit(ctx, req(&authv2.Caller{Forge: f.forge.host, Subject: "77", Token: "tau_000000000000000000000000_x"}, ""))
	require.Error(t, err)

	got, err := AdmitAll{}.Admit(ctx, Caller{})
	require.NoError(t, err)
	require.True(t, got.Admitted)
}

// failing is a kvdb that stops answering when told to.
type failing struct {
	kvdb.Instance
	fail     bool
	failPuts bool
}

var errStore = errors.New("store down")

func (f *failing) Get(ctx context.Context, k string) ([]byte, error) {
	if f.fail {
		return nil, errStore
	}
	return f.Instance.Get(ctx, k)
}

func (f *failing) Put(ctx context.Context, k string, v []byte) error {
	if f.fail || f.failPuts {
		return errStore
	}
	return f.Instance.Put(ctx, k, v)
}

func (f *failing) Delete(ctx context.Context, k string) error {
	if f.fail || f.failPuts {
		return errStore
	}
	return f.Instance.Delete(ctx, k)
}

func (f *failing) List(ctx context.Context, p string) ([]string, error) {
	if f.fail {
		return nil, errStore
	}
	return f.Instance.List(ctx, p)
}

// What auth keeps fails as the store it is kept in fails: an error, never an
// answer made up from nothing.
func TestStoreOutagesAreErrors(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	ctx := t.Context()
	admin := f.adminToken()
	u, tok := f.local("dev", authv2.Role_ROLE_MEMBER, authv2.Capability_CAPABILITY_LOGIN, authv2.Capability_CAPABILITY_APIKEY)
	api, err := f.users().CreateToken(ctx, req(&authv2.CreateTokenRequest{Name: "x"}, tok))
	require.NoError(t, err)
	in, err := f.sessions().Login(ctx, req(&authv2.LoginRequest{Name: "dev", Password: "dev password"}, ""))
	require.NoError(t, err)
	refresh := in.Msg.GetSession().GetRefreshToken()
	inv, err := f.users().CreateInvite(ctx, req(&authv2.CreateInviteRequest{}, admin))
	require.NoError(t, err)
	f.forge.give("tok", identity("5", "eve"))
	f.linkedAccount("eve", "tok")
	v, c := binding()
	az, err := f.sessions().Authorize(ctx, req(&authv2.AuthorizeRequest{Provider: f.forge.host, RedirectUri: loopback, BindingChallenge: c, Username: "eve"}, ""))
	require.NoError(t, err)
	cd, state := f.forge.approve(az.Msg.GetUrl(), "tok")
	dev, err := f.sessions().DeviceStart(ctx, req(&authv2.DeviceStartRequest{Provider: f.forge.host, Username: "eve"}, ""))
	require.NoError(t, err)

	kv := &failing{Instance: f.db}
	f.s.store.db, f.db = kv, kv
	other := f.peer()

	// Sessions, sign-ins in flight and node keys are kept in kvdb.
	kv.fail = true
	for name, call := range map[string]func() error{
		"login": func() error {
			_, err := f.sessions().Login(ctx, req(&authv2.LoginRequest{Name: "dev", Password: "dev password"}, ""))
			return err
		},
		"refresh": func() error {
			_, err := f.sessions().Refresh(ctx, req(&authv2.RefreshRequest{RefreshToken: refresh}, ""))
			return err
		},
		"logout": func() error {
			_, err := f.sessions().Logout(ctx, req(&authv2.LogoutRequest{RefreshToken: refresh}, ""))
			return err
		},
		"exchange": func() error {
			_, err := f.sessions().Exchange(ctx, req(&authv2.ExchangeRequest{State: state, Code: cd, BindingVerifier: v}, ""))
			return err
		},
		"authorize": func() error {
			_, err := f.sessions().Authorize(ctx, req(&authv2.AuthorizeRequest{Provider: f.forge.host, RedirectUri: loopback, BindingChallenge: c}, ""))
			return err
		},
		"device start": func() error {
			_, err := f.sessions().DeviceStart(ctx, req(&authv2.DeviceStartRequest{Provider: f.forge.host}, ""))
			return err
		},
		"device poll": func() error {
			_, err := f.sessions().DevicePoll(ctx, req(&authv2.DevicePollRequest{Provider: f.forge.host, DeviceCode: dev.Msg.GetDeviceCode()}, ""))
			return err
		},
		"pasted": func() error {
			_, err := f.sessions().Pasted(ctx, req(&authv2.PastedRequest{Provider: f.forge.host, Token: "tok", Username: "eve"}, ""))
			return err
		},
		"sign a fresh key": func() error {
			_, err := (&sessionHandler{other}).Login(ctx, req(&authv2.LoginRequest{Name: "root", Password: f.adminP}, ""))
			return err
		},
	} {
		require.Error(t, call(), name)
	}
	kv.fail = false

	// A node that may not write auth's database yet answers its reads, and refuses
	// its writes: here, one restored from a snapshot its database does not hold.
	behind := replication.VersionVector{"a site it has not heard from": 1}
	f.s.db.quorum.need.Store(&behind)
	for name, call := range map[string]func() error{
		"whoami":     func() error { _, err := f.sessions().Whoami(ctx, req(&authv2.WhoamiRequest{}, tok)); return err },
		"list users": func() error { _, err := f.users().ListUsers(ctx, req(&authv2.ListUsersRequest{}, admin)); return err },
	} {
		require.NoError(t, call(), name)
	}
	for name, call := range map[string]func() error{
		"create": func() error {
			_, err := f.s.create(ctx, newUser{Name: "new", Email: "n@x", Role: roleAdmin})
			return err
		},
		"set role": func() error {
			_, err := f.users().SetRole(ctx, req(&authv2.SetRoleRequest{Id: u.GetId(), Role: authv2.Role_ROLE_ADMIN}, admin))
			return err
		},
		"set disabled": func() error {
			_, err := f.users().SetDisabled(ctx, req(&authv2.SetDisabledRequest{Id: u.GetId(), Disabled: true}, admin))
			return err
		},
		"delete user": func() error {
			_, err := f.users().DeleteUser(ctx, req(&authv2.UserRequest{Id: u.GetId()}, admin))
			return err
		},
		"set password": func() error {
			_, err := f.users().SetPassword(ctx, req(&authv2.SetPasswordRequest{Password: "another password"}, tok))
			return err
		},
		"create invite": func() error {
			_, err := f.users().CreateInvite(ctx, req(&authv2.CreateInviteRequest{}, admin))
			return err
		},
		"delete invite": func() error {
			_, err := f.users().DeleteInvite(ctx, req(&authv2.UserRequest{Id: inv.Msg.GetId()}, admin))
			return err
		},
		"create token": func() error {
			_, err := f.users().CreateToken(ctx, req(&authv2.CreateTokenRequest{}, tok))
			return err
		},
		"revoke token": func() error {
			_, err := f.users().RevokeToken(ctx, req(&authv2.RevokeTokenRequest{Id: api.Msg.GetId()}, tok))
			return err
		},
		"sign up": func() error {
			_, err := f.sessions().SignUp(ctx, req(&authv2.SignUpRequest{Username: "late", Password: "late password"}, ""))
			return err
		},
		"logout": func() error {
			_, err := f.sessions().Logout(ctx, req(&authv2.LogoutRequest{}, tok))
			return err
		},
		"link": func() error { return f.s.link(ctx, u.GetId(), "i", "s", "l") },
	} {
		require.Error(t, call(), name)
	}
	f.s.db.quorum.need.Store(nil)

	// Accounts are kept in auth's database.
	require.NoError(t, f.s.db.db.Close())
	for name, call := range map[string]func() error{
		"login": func() error {
			_, err := f.sessions().Login(ctx, req(&authv2.LoginRequest{Name: "dev", Password: "dev password"}, ""))
			return err
		},
		"whoami": func() error { _, err := f.sessions().Whoami(ctx, req(&authv2.WhoamiRequest{}, tok)); return err },
		"api key": func() error {
			_, err := f.identity().Verify(ctx, req(&authv2.VerifyRequest{Token: api.Msg.GetSecret()}, ""))
			return err
		},
		"pasted": func() error {
			_, err := f.sessions().Pasted(ctx, req(&authv2.PastedRequest{Provider: f.forge.host, Token: "tok", Username: "eve"}, ""))
			return err
		},
		"list users":   func() error { _, err := f.users().ListUsers(ctx, req(&authv2.ListUsersRequest{}, admin)); return err },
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
	var ce *connect.Error
	require.False(t, errors.As(errStore, &ce))
}
