package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"connectrpc.com/connect"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
)

const loopback = "http://127.0.0.1:53111/callback"

func binding() (verifier, challengeOf string) {
	v := randomToken()
	return v, challenge(v)
}

// browserSignIn signs in as username through the forge, which answers for token.
func (f *fx) browserSignIn(provider, redirect, token, username string) (*authv1.SignedIn, error) {
	f.t.Helper()
	return f.browserSignInAt(f.forge.oauthServer, provider, redirect, token, username, "")
}

// browserSignInAt is a browser sign-in whose provider is o, as username, or as
// the caller bearer is when it is set.
func (f *fx) browserSignInAt(o *oauthServer, provider, redirect, token, username, bearer string) (*authv1.SignedIn, error) {
	f.t.Helper()
	v, c := binding()
	az, err := again(f.t, f.sessions().Authorize, req(&authv1.AuthorizeRequest{Provider: provider, RedirectUri: redirect, BindingChallenge: c, Username: username}, ""))
	require.NoError(f.t, err)
	code, state := o.approve(az.Msg.GetUrl(), token)
	require.Equal(f.t, az.Msg.GetState(), state)
	resp, err := f.sessions().Exchange(f.t.Context(), req(&authv1.ExchangeRequest{State: state, Code: code, BindingVerifier: v}, bearer))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// A forge stands in for the password of an account it was linked to: the
// sign-in names the account, and no sign-in makes one.
func TestForgeBrowserSignIn(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	f.forge.give("gho_alice", identity("42", "alice"))
	_, err := f.browserSignIn(f.forge.host, loopback, "gho_alice", "alice")
	require.Equal(t, connect.CodePermissionDenied, code(t, err), "a forge sign-in made an account")
	alice, _ := f.linkedAccount("alice", "gho_alice")
	f.account("bob")

	in, err := f.browserSignIn(f.forge.host, loopback, "gho_alice", "alice")
	require.NoError(t, err)
	// The tau session and the forge's own credential come back, apart.
	require.Equal(t, alice.GetId(), in.GetSession().GetUser().GetId())
	require.Equal(t, "alice", in.GetSession().GetUser().GetName())
	require.Empty(t, in.GetSession().GetUser().GetEmail(), "the forge's email became the account's")
	require.Equal(t, []*authv1.Link{{Issuer: f.forge.host, Subject: "42", Login: "alice"}}, in.GetSession().GetUser().GetLinks())
	require.NotContains(t, in.GetSession().GetAccessToken(), "gho_alice")
	require.NotContains(t, in.GetSession().GetRefreshToken(), "gho_alice")
	require.Equal(t, &authv1.Connection{Host: f.forge.host, Subject: "42", Login: "alice", ExpiresUnix: f.now.Unix() + 3600, Scopes: []string{"repo", "read:user"}, Refreshable: true, SignIn: authv1.SignInLink_SIGN_IN_LINK_THIS_USER}, in.GetConnection())
	ft := in.GetForge()
	require.Equal(t, f.forge.host, ft.GetHost())
	require.Equal(t, "gho_alice", ft.GetAccessToken())
	require.Equal(t, "forge-refresh", ft.GetRefreshToken())
	require.Equal(t, []string{"repo", "read:user"}, ft.GetScopes())
	require.NotZero(t, ft.GetExpiresUnix())

	// The redemption carried the client secret and the PKCE verifier.
	require.Equal(t, "client-1", f.forge.lastForm.Get("client_id"))
	require.NotEmpty(t, f.forge.lastForm.Get("code_verifier"))

	// The cloud keeps no forge token.
	keys, err := f.db.List(t.Context(), "/")
	require.NoError(t, err)
	for _, k := range keys {
		v, err := f.db.Get(t.Context(), k)
		require.NoError(t, err)
		require.NotContains(t, string(v), "gho_alice", k)
	}

	// Signing in again is the same user.
	again, err := f.browserSignIn(f.forge.host, "https://console.example/auth/callback", "gho_alice", "alice")
	require.NoError(t, err)
	require.Equal(t, in.GetSession().GetUser().GetId(), again.GetSession().GetUser().GetId())

	// It signs in no account it is not linked to, and only a named one.
	_, err = f.browserSignIn(f.forge.host, loopback, "gho_alice", "bob")
	require.Equal(t, connect.CodePermissionDenied, code(t, err))
	_, err = f.browserSignIn(f.forge.host, loopback, "gho_alice", "")
	require.Equal(t, connect.CodeInvalidArgument, code(t, err))
}

func TestExchangeIsBoundToTheClientThatStartedIt(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	f.forge.give("gho_alice", identity("42", "alice"))
	f.linkedAccount("alice", "gho_alice")
	ctx := t.Context()

	v, c := binding()
	az, err := f.sessions().Authorize(ctx, req(&authv1.AuthorizeRequest{Provider: f.forge.host, RedirectUri: loopback, BindingChallenge: c, Username: "alice"}, ""))
	require.NoError(t, err)
	code, state := f.forge.approve(az.Msg.GetUrl(), "gho_alice")

	// Someone who intercepted the redirect has the code and the state, but not
	// the binding secret.
	_, err = f.sessions().Exchange(ctx, req(&authv1.ExchangeRequest{State: state, Code: code, BindingVerifier: "guess"}, ""))
	require.Equal(t, connect.CodePermissionDenied, code2(t, err))

	// The client that started it still can, once: the forge's code is spent.
	_, err = f.sessions().Exchange(ctx, req(&authv1.ExchangeRequest{State: state, Code: code, BindingVerifier: v}, ""))
	require.NoError(t, err)
	_, err = f.sessions().Exchange(ctx, req(&authv1.ExchangeRequest{State: state, Code: code, BindingVerifier: v}, ""))
	require.Equal(t, connect.CodePermissionDenied, code2(t, err))

	// An unknown state; an expired one.
	_, err = f.sessions().Exchange(ctx, req(&authv1.ExchangeRequest{State: "nope", Code: code, BindingVerifier: v}, ""))
	require.Equal(t, connect.CodeInvalidArgument, code2(t, err))
	v, c = binding()
	az, err = f.sessions().Authorize(ctx, req(&authv1.AuthorizeRequest{Provider: f.forge.host, RedirectUri: loopback, BindingChallenge: c}, ""))
	require.NoError(t, err)
	code, state = f.forge.approve(az.Msg.GetUrl(), "gho_alice")
	f.now = f.now.Add(pendingTTL)
	_, err = f.sessions().Exchange(ctx, req(&authv1.ExchangeRequest{State: state, Code: code, BindingVerifier: v}, ""))
	require.Equal(t, connect.CodeInvalidArgument, code2(t, err))
}

func code2(t *testing.T, err error) connect.Code { return code(t, err) }

func TestExchangeRefusals(t *testing.T) {
	f := newFx(t)
	f.forge.give("gho_alice", identity("42", "alice"))
	ctx := t.Context()

	// An account the identity is not linked to is refused.
	f.account("alice")
	_, err := f.browserSignIn(f.forge.host, loopback, "gho_alice", "alice")
	require.Equal(t, connect.CodePermissionDenied, code(t, err))

	// The forge refuses the code (a wrong secret).
	f.forge.secret = "rotated"
	_, err = f.browserSignIn(f.forge.host, loopback, "gho_alice", "alice")
	require.Equal(t, connect.CodePermissionDenied, code(t, err))
	f.forge.secret = "client-secret"

	// The forge's identity face is down.
	f.forge.breaks(true)
	_, err = f.browserSignIn(f.forge.host, loopback, "gho_alice", "alice")
	require.Equal(t, connect.CodeUnavailable, code(t, err))
	f.forge.breaks(false)

	// The client secret is not in the vault.
	f2 := newFx(t)
	f2.forge.give("gho_alice", identity("42", "alice"))
	require.NoError(t, f2.cloud.Delete(ctx, OAuthSecretName(f2.forge.host)))
	_, err = f2.browserSignIn(f2.forge.host, loopback, "gho_alice", "alice")
	require.Equal(t, connect.CodeUnavailable, code(t, err))

	// The provider's client id changed between the two halves.
	v, c := binding()
	az, err := f.sessions().Authorize(ctx, req(&authv1.AuthorizeRequest{Provider: f.forge.host, RedirectUri: loopback, BindingChallenge: c}, ""))
	require.NoError(t, err)
	cd, state := f.forge.approve(az.Msg.GetUrl(), "gho_alice")
	f.s.cfg.Forges[0].ClientID = "client-2"
	_, err = f.sessions().Exchange(ctx, req(&authv1.ExchangeRequest{State: state, Code: cd, BindingVerifier: v}, ""))
	require.Equal(t, connect.CodeInvalidArgument, code(t, err))
}

func TestAuthorizeRefusals(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	_, c := binding()
	for _, redirect := range []string{
		"http://example.com/callback",
		"http://127.0.0.1/callback",
		"http://127.0.0.1:5000/other",
		"http://127.0.0.1:5000/callback?x=1",
		"http://localhost:5000/callback",
		"https://127.0.0.1:5000/callback",
		"http://user@127.0.0.1:5000/callback",
		"https://console.example/auth/callback/extra",
		"https://console.example",
		"::",
	} {
		_, err := f.sessions().Authorize(ctx, req(&authv1.AuthorizeRequest{Provider: f.forge.host, RedirectUri: redirect, BindingChallenge: c}, ""))
		require.Equal(t, connect.CodeInvalidArgument, code(t, err), redirect)
	}
	for _, ch := range []string{"", "short", "!!!"} {
		_, err := f.sessions().Authorize(ctx, req(&authv1.AuthorizeRequest{Provider: f.forge.host, RedirectUri: loopback, BindingChallenge: ch}, ""))
		require.Equal(t, connect.CodeInvalidArgument, code(t, err), ch)
	}
	for _, p := range []string{f.plain.host, "nobody.example", ""} {
		_, err := f.sessions().Authorize(ctx, req(&authv1.AuthorizeRequest{Provider: p, RedirectUri: loopback, BindingChallenge: c}, ""))
		require.Equal(t, connect.CodeInvalidArgument, code(t, err), p)
	}
	// IPv6 loopback is a loopback.
	_, err := again(t, f.sessions().Authorize, req(&authv1.AuthorizeRequest{Provider: f.forge.host, RedirectUri: "http://[::1]:4000/callback", BindingChallenge: c}, ""))
	require.NoError(t, err)
}

func TestProviders(t *testing.T) {
	f := newFx(t, func(c *Config) {
		c.OIDC = []OIDCProvider{{Name: "corp", Issuer: "https://idp.example", ClientID: "c"}}
	})
	resp, err := f.sessions().Providers(t.Context(), req(&authv1.ProvidersRequest{}, ""))
	require.NoError(t, err)
	require.True(t, resp.Msg.GetPassword())
	byID := map[string]*authv1.Provider{}
	for _, p := range resp.Msg.GetProviders() {
		byID[p.GetId()] = p
	}
	require.Len(t, byID, 3)
	require.True(t, byID[f.forge.host].GetBrowser() && byID[f.forge.host].GetDevice() && byID[f.forge.host].GetPasted())
	require.True(t, byID[f.plain.host].GetPasted())
	require.False(t, byID[f.plain.host].GetBrowser())
	require.Equal(t, authv1.ProviderKind_PROVIDER_KIND_OIDC, byID["corp"].GetKind())
}

func TestPastedSignIn(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	ctx := t.Context()
	// A forge with no OAuth app still stands in for a password with a token pasted:
	// its identity face is mandatory.
	f.plain.give("pat", identity("7", "carol"))
	_, carol := f.account("carol")
	_, err := f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: f.plain.host, Token: "pat"}, carol))
	require.NoError(t, err)
	in, err := f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: f.plain.host, Token: "pat", Username: "carol"}, ""))
	require.NoError(t, err)
	require.Equal(t, "carol", in.Msg.GetSession().GetUser().GetName())
	require.Equal(t, "pat", in.Msg.GetForge().GetAccessToken())

	_, err = f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: f.plain.host, Token: "wrong", Username: "carol"}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: f.plain.host}, ""))
	require.Equal(t, connect.CodeInvalidArgument, code(t, err))
	_, err = f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: "nobody.example", Token: "pat"}, ""))
	require.Equal(t, connect.CodeInvalidArgument, code(t, err))
	f.plain.give("nobody", identity("8", ""))
	_, err = f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: f.plain.host, Token: "nobody", Username: "carol"}, ""))
	require.Equal(t, connect.CodeUnavailable, code(t, err), "a forge naming nobody signed someone in")
}

// One forge identity may stand in for several accounts' passwords: each
// sign-in names its account, and a deleted account takes only its own link.
func TestOneIdentitySignsInEveryAccountItIsLinkedTo(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	f.forge.give("tok", identity("42", "alice"))
	alice, _ := f.linkedAccount("alice", "tok")
	work, _ := f.linkedAccount("alice-work", "tok")

	for _, want := range []*authv1.User{alice, work} {
		in, err := f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: f.forge.host, Token: "tok", Username: want.GetName()}, ""))
		require.NoError(t, err)
		require.Equal(t, want.GetId(), in.Msg.GetSession().GetUser().GetId())
	}

	_, err := f.users().DeleteUser(ctx, req(&authv1.UserRequest{Id: alice.GetId()}, f.adminToken()))
	require.NoError(t, err)
	_, err = f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: f.forge.host, Token: "tok", Username: "alice"}, ""))
	require.Equal(t, connect.CodePermissionDenied, code(t, err))
	in, err := f.sessions().Pasted(ctx, req(&authv1.PastedRequest{Provider: f.forge.host, Token: "tok", Username: "alice-work"}, ""))
	require.NoError(t, err)
	require.Equal(t, work.GetId(), in.Msg.GetSession().GetUser().GetId())
}

func TestDeviceSignIn(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	ctx := t.Context()
	f.forge.give("gho_dev", identity("9", "dana"))
	f.linkedAccount("dana", "gho_dev")

	start, err := f.sessions().DeviceStart(ctx, req(&authv1.DeviceStartRequest{Provider: f.forge.host, Username: "dana"}, ""))
	require.NoError(t, err)
	require.Equal(t, "USER-0001", start.Msg.GetUserCode())
	require.EqualValues(t, 1, start.Msg.GetIntervalSeconds())

	// Approved while the poll waits.
	go func() {
		time.Sleep(200 * time.Millisecond)
		f.forge.approveDevice(start.Msg.GetUserCode(), "gho_dev")
	}()
	poll, err := f.sessions().DevicePoll(ctx, req(&authv1.DevicePollRequest{Provider: f.forge.host, DeviceCode: start.Msg.GetDeviceCode()}, ""))
	require.NoError(t, err)
	require.False(t, poll.Msg.GetPending())
	require.Equal(t, "dana", poll.Msg.GetSignedIn().GetSession().GetUser().GetName())
	require.Equal(t, "gho_dev", poll.Msg.GetSignedIn().GetForge().GetAccessToken())

	// The code is spent, at the forge.
	_, err = f.sessions().DevicePoll(ctx, req(&authv1.DevicePollRequest{Provider: f.forge.host, DeviceCode: start.Msg.GetDeviceCode()}, ""))
	require.Equal(t, connect.CodePermissionDenied, code(t, err))

	// Denied.
	start, err = f.sessions().DeviceStart(ctx, req(&authv1.DeviceStartRequest{Provider: f.forge.host}, ""))
	require.NoError(t, err)
	f.forge.deny(start.Msg.GetUserCode())
	_, err = f.sessions().DevicePoll(ctx, req(&authv1.DevicePollRequest{Provider: f.forge.host, DeviceCode: start.Msg.GetDeviceCode()}, ""))
	require.Equal(t, connect.CodePermissionDenied, code(t, err))

	// Another provider's code, and no device flow at all.
	_, err = f.sessions().DevicePoll(ctx, req(&authv1.DevicePollRequest{Provider: f.plain.host, DeviceCode: start.Msg.GetDeviceCode()}, ""))
	require.Equal(t, connect.CodeInvalidArgument, code(t, err))
	_, err = f.sessions().DeviceStart(ctx, req(&authv1.DeviceStartRequest{Provider: f.plain.host}, ""))
	require.Equal(t, connect.CodeInvalidArgument, code(t, err), "a forge that signs nobody in started a device flow")
}

func TestDevicePollPending(t *testing.T) {
	f := newFx(t, func(c *Config) { c.SignUp = SignUpOpen })
	f.s.pollFor = 1500 * time.Millisecond
	start, err := again(t, f.sessions().DeviceStart, req(&authv1.DeviceStartRequest{Provider: f.forge.host}, ""))
	require.NoError(t, err)
	poll, err := f.sessions().DevicePoll(t.Context(), req(&authv1.DevicePollRequest{Provider: f.forge.host, DeviceCode: start.Msg.GetDeviceCode()}, ""))
	require.NoError(t, err)
	require.True(t, poll.Msg.GetPending())
}

// idp is an OIDC issuer on loopback, which auth discovers over plain http.
type idp struct {
	*oauthServer
	key *ecdsa.PrivateKey
	url string
}

func serveIDP(t *testing.T) *idp {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	p := &idp{oauthServer: newOAuthServer(t), key: key}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	p.url, p.base = srv.URL, srv.URL
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"issuer": p.url, "authorization_endpoint": p.url + "/authorize", "token_endpoint": p.url + "/token", "jwks_uri": p.url + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k", Algorithm: "ES256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", p.handleToken)
	return p
}

// signs makes the issuer answer with an ID token for claims, its times on f's
// clock.
func (p *idp) signs(f *fx, claims jwt.MapClaims) {
	p.idToken = func(nonce string) string {
		c := jwt.MapClaims{"nonce": nonce, "iat": f.now.Unix(), "exp": f.now.Add(time.Hour).Unix()}
		for k, v := range claims {
			c[k] = v
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodES256, c)
		tok.Header["kid"] = "k"
		s, err := tok.SignedString(p.key)
		require.NoError(f.t, err)
		return s
	}
}

func TestOIDCSignIn(t *testing.T) {
	p := serveIDP(t)
	f := newFx(t, func(c *Config) {
		c.SignUp = SignUpOpen
		c.OIDC = []OIDCProvider{{Name: "corp", Issuer: p.url, ClientID: "oidc-client"}}
	})
	require.NoError(t, rpctest.Sent(t, func() error { return f.cloud.Set(t.Context(), OIDCSecretName("corp"), []byte(p.secret)) }))
	p.signs(f, jwt.MapClaims{
		"iss": p.url, "sub": "corp-sub-1", "aud": "oidc-client",
		"email": "Erin@Corp.example", "email_verified": true, "preferred_username": "erin",
	})
	// The issuer stands in for the password of an account it was linked to.
	erin, bearer := f.account("erin")
	linked, err := f.browserSignInAt(p.oauthServer, "corp", loopback, "x", "", bearer)
	require.NoError(t, err)
	require.Nil(t, linked.GetSession(), "linking an issuer signed someone in")

	v, c := binding()
	az, err := f.sessions().Authorize(t.Context(), req(&authv1.AuthorizeRequest{Provider: "corp", RedirectUri: loopback, BindingChallenge: c, Username: "erin"}, ""))
	require.NoError(t, err)
	u, err := url.Parse(az.Msg.GetUrl())
	require.NoError(t, err)
	require.Contains(t, u.Query().Get("scope"), "openid")
	require.NotEmpty(t, u.Query().Get("nonce"))

	cd, state := p.approve(az.Msg.GetUrl(), "opaque-access")
	in, err := f.sessions().Exchange(t.Context(), req(&authv1.ExchangeRequest{State: state, Code: cd, BindingVerifier: v}, ""))
	require.NoError(t, err)
	user := in.Msg.GetSession().GetUser()
	require.Equal(t, erin.GetId(), user.GetId())
	require.Equal(t, "erin", user.GetName())
	require.Equal(t, []*authv1.Link{{Issuer: p.url, Subject: "corp-sub-1", Login: "erin"}}, user.GetLinks())
	require.Nil(t, in.Msg.GetForge(), "an OIDC sign-in obtains no forge credential")
	require.Nil(t, in.Msg.GetConnection())

	// A token whose nonce is not the one sent is refused.
	p.signs(f, jwt.MapClaims{"iss": p.url, "sub": "x", "aud": "oidc-client", "nonce": "replayed"})
	_, err = f.browserSignInAt(p.oauthServer, "corp", loopback, "x", "erin", "")
	require.Equal(t, connect.CodePermissionDenied, code(t, err))
}

func TestOIDCDiscoveryFailure(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(down.Close)
	f := newFx(t, func(c *Config) { c.OIDC = []OIDCProvider{{Name: "down", Issuer: down.URL + "/nothing", ClientID: "c"}} })
	_, c := binding()
	_, err := f.sessions().Authorize(t.Context(), req(&authv1.AuthorizeRequest{Provider: "down", RedirectUri: loopback, BindingChallenge: c}, ""))
	require.Equal(t, connect.CodeUnavailable, code(t, err))
	var ce *connect.Error
	require.True(t, errors.As(err, &ce))
}
