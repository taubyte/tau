package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/oauth2"

	forge "github.com/taubyte/tau/pkg/clients/git"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/oidc"
)

// broker.go signs people in through a provider: a forge, through this cloud's own
// OAuth app there, or a bring-your-own OIDC provider.
//
//  1. Authorize: the client names a provider, where to come back to, and a binding
//     challenge (the SHA-256 of a secret only it holds). Auth checks the redirect
//     against the allow-list, makes the state, the PKCE verifier and (OIDC) the
//     nonce, keeps them in a pending row keyed by the state's digest, and returns
//     the provider's URL.
//  2. The provider sends the browser back with a code and the state.
//  3. Exchange: the client sends both and its binding secret, which proves the
//     redeemer started the sign-in, so an intercepted code is useless. Auth redeems
//     the code with its client secret, learns who the token is (or verifies the ID
//     token), signs the user in, and returns a tau session beside the forge's token,
//     which it keeps no copy of. A signed-in caller is connecting instead
//     (connect.go).
//
// The pending row is replicated, so Exchange may land on another node. It need not
// be one-time: the provider redeems a code once.
//
// The device flow (RFC 8628) and a pasted token are the CLI's other ways in. A
// caller names a provider, never a URL: every URL fetched is operator-configured or
// derived from a driver's host.

const (
	pendingTTL = 10 * time.Minute
	// callbackPath is the one path a loopback redirect may name.
	callbackPath = "/callback"
)

// pollFor bounds one DevicePoll; the client calls again while pending.
const pollFor = 25 * time.Second

type provider struct {
	id     string
	oauth  *oauth2.Config
	pkce   bool
	device bool
	// forge is the host for a forge provider; empty for OIDC.
	forge string
	oidc  *oidc.Provider
	// secret is the name of the client secret among auth's own, as genesis.yaml
	// gives it.
	secret string
	// client reaches the provider's endpoints: a forge's own transport, so a
	// forge behind a private CA is signed in through, or auth's for OIDC.
	client *http.Client
}

func (s *Service) providerList() []*authv1.Provider {
	var out []*authv1.Provider
	apps := map[string]bool{}
	for _, f := range s.cfg.Forges {
		apps[f.Host] = true
		p := &authv1.Provider{Id: f.Host, Name: f.Host, Kind: authv1.ProviderKind_PROVIDER_KIND_FORGE, Pasted: true}
		if o, err := s.forges.OAuth(f.Host); err == nil {
			p.Browser, p.Device = true, o.DeviceURL != ""
		}
		out = append(out, p)
	}
	if s.forges != nil {
		for _, h := range s.forges.Hosts() {
			if !apps[h] {
				out = append(out, &authv1.Provider{Id: h, Name: h, Kind: authv1.ProviderKind_PROVIDER_KIND_FORGE, Pasted: true})
			}
		}
	}
	for _, o := range s.cfg.OIDC {
		out = append(out, &authv1.Provider{Id: o.Name, Name: o.Name, Kind: authv1.ProviderKind_PROVIDER_KIND_OIDC, Browser: true})
	}
	return out
}

func invalid(format string, a ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("auth: "+format, a...))
}

func (s *Service) resolve(ctx context.Context, id, redirect string) (*provider, error) {
	for _, f := range s.cfg.Forges {
		if f.Host != id {
			continue
		}
		o, err := s.forges.OAuth(f.Host)
		if err != nil {
			return nil, invalid("%s offers no browser sign-in: %v", id, err)
		}
		style := oauth2.AuthStyleInHeader
		if o.SecretInBody {
			style = oauth2.AuthStyleInParams
		}
		return &provider{
			id: id, forge: f.Host, pkce: o.PKCE, device: o.DeviceURL != "", secret: OAuthSecretName(f.Host), client: oidc.Client(o.Client),
			oauth: &oauth2.Config{
				ClientID:    f.ClientID,
				Endpoint:    oauth2.Endpoint{AuthURL: o.AuthorizeURL, TokenURL: o.TokenURL, DeviceAuthURL: o.DeviceURL, AuthStyle: style},
				RedirectURL: redirect,
				Scopes:      o.Scopes,
			},
		}, nil
	}
	for _, o := range s.cfg.OIDC {
		if o.Name != id {
			continue
		}
		disc, err := s.discover(ctx, o)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		d := disc.Document()
		scopes := o.Scopes
		if len(scopes) == 0 {
			scopes = []string{"email", "profile"}
		}
		return &provider{
			id: id, oidc: disc, pkce: true, secret: OIDCSecretName(o.Name), client: s.http,
			oauth: &oauth2.Config{
				ClientID:    o.ClientID,
				Endpoint:    oauth2.Endpoint{AuthURL: d.AuthorizationEndpoint, TokenURL: d.TokenEndpoint, AuthStyle: oauth2.AuthStyleInParams},
				RedirectURL: redirect,
				Scopes:      append([]string{"openid"}, scopes...),
			},
		}, nil
	}
	return nil, invalid("no sign-in provider %q", id)
}

func (s *Service) discover(ctx context.Context, o OIDCProvider) (*oidc.Provider, error) {
	s.oidcMu.Lock()
	defer s.oidcMu.Unlock()
	if p, ok := s.providers[o.Name]; ok {
		return p, nil
	}
	p, err := oidc.Discover(ctx, s.http, o.Issuer, s.now)
	if err != nil {
		return nil, err
	}
	s.providers[o.Name] = p
	return p, nil
}

// allowedRedirect is a loopback address at /callback on any port, or one of
// the configured console callbacks exactly.
func (s *Service) allowedRedirect(raw string) bool {
	if slices.Contains(s.cfg.Redirects, raw) {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Path != callbackPath || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback() && u.Port() != ""
}

func isLoopback(u *url.URL) bool {
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "http" && ip != nil && ip.IsLoopback()
}

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *Service) authorize(ctx context.Context, req *authv1.AuthorizeRequest) (*authv1.AuthorizeResponse, error) {
	if !s.allowedRedirect(req.GetRedirectUri()) {
		return nil, invalid("redirect %q is not one this cloud returns to", req.GetRedirectUri())
	}
	if b, err := base64.RawURLEncoding.DecodeString(req.GetBindingChallenge()); err != nil || len(b) != sha256.Size {
		return nil, invalid("a binding challenge is base64url(sha256(verifier))")
	}
	p, err := s.resolve(ctx, req.GetProvider(), req.GetRedirectUri())
	if err != nil {
		return nil, err
	}
	now := s.now()
	row := &authv1.PendingRow{
		Provider: p.id, Redirect: req.GetRedirectUri(), Verifier: oauth2.GenerateVerifier(), Binding: req.GetBindingChallenge(),
		Username: req.GetUsername(), ClientId: p.oauth.ClientID, Created: now.UnixNano(), Expires: now.Add(pendingTTL).UnixNano(),
	}
	opts := []oauth2.AuthCodeOption{}
	if p.pkce {
		opts = append(opts, oauth2.S256ChallengeOption(row.Verifier))
	}
	if p.oidc != nil {
		row.Nonce = randomToken()
		opts = append(opts, oauth2.SetAuthURLParam("nonce", row.Nonce))
	}
	state, err := s.keys.seal(ctx, sealPending, row)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return &authv1.AuthorizeResponse{Url: p.oauth.AuthCodeURL(state, opts...), State: state, ExpiresUnix: now.Add(pendingTTL).Unix()}, nil
}

type signedInAs struct {
	issuer, subject, login, email string
}

func (s *Service) exchange(ctx context.Context, as *principal, req *authv1.ExchangeRequest) (*authv1.SignedIn, error) {
	// A SEALED STATE IS NOT SPENT here: the forge's code is single-use, and only
	// the client holding the binding verifier gets past the check below.
	var row authv1.PendingRow
	switch err := s.keys.open(ctx, sealPending, req.GetState(), &row); {
	case errors.Is(err, errSealed):
		return nil, invalid("no sign-in is waiting on that state")
	case err != nil:
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if s.now().UnixNano() >= row.Expires {
		return nil, invalid("that sign-in has expired")
	}
	if subtle.ConstantTimeCompare([]byte(challenge(req.GetBindingVerifier())), []byte(row.Binding)) != 1 {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("auth: the binding verifier does not match the sign-in"))
	}
	p, err := s.resolve(ctx, row.Provider, row.Redirect)
	if err != nil {
		return nil, err
	}
	if p.oauth.ClientID != row.ClientId {
		return nil, invalid("the provider's configuration changed during the sign-in")
	}
	if err := s.withSecret(ctx, p); err != nil {
		return nil, err
	}
	opts := []oauth2.AuthCodeOption{}
	if p.pkce {
		opts = append(opts, oauth2.VerifierOption(row.Verifier))
	}
	tok, err := p.oauth.Exchange(oauthContext(ctx, p), req.GetCode(), opts...)
	if err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("auth: %s refused the code: %w", p.id, err))
	}

	var who signedInAs
	if p.oidc != nil {
		raw, _ := tok.Extra("id_token").(string)
		id, err := p.oidc.Verify(ctx, raw, p.oauth.ClientID, row.Nonce)
		if err != nil {
			return nil, connect.NewError(connect.CodePermissionDenied, err)
		}
		who = signedInAs{issuer: id.Issuer, subject: id.Subject, login: id.Name}
		if id.EmailVerified {
			who.email = id.Email
		}
		// A signed-in caller links the issuer's identity to their account, to
		// stand in for its password from then on.
		if as != nil {
			if err := s.link(ctx, as.user.ID, who.issuer, who.subject, who.login); err != nil {
				return nil, err
			}
			return &authv1.SignedIn{}, nil
		}
		u, err := s.signIn(ctx, who, row.Username)
		if err != nil {
			return nil, err
		}
		sess, err := s.issue(ctx, u)
		if err != nil {
			return nil, err
		}
		return &authv1.SignedIn{Session: sess}, nil
	}
	return s.signInForge(ctx, as, p.forge, tok, row.Username)
}

func (s *Service) withSecret(ctx context.Context, p *provider) error {
	secret, err := s.keys.Secret(ctx, p.secret)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, err)
	}
	p.oauth.ClientSecret = string(secret)
	return nil
}

// oauthContext is ctx carrying the client p's endpoints are reached with.
func oauthContext(ctx context.Context, p *provider) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, p.client)
}

// signInForge asks host who tok is, then signs in the account named username it
// is linked to; or, when as is a signed-in caller, links it to them. Either way
// the credential goes back to the client.
func (s *Service) signInForge(ctx context.Context, as *principal, host string, tok *oauth2.Token, username string) (*authv1.SignedIn, error) {
	who, err := s.whoOnForge(ctx, host, tok.AccessToken)
	if err != nil {
		return nil, err
	}
	ft := &authv1.ForgeToken{Host: host, AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, TokenType: tok.Type(), Subject: who.subject, Login: who.login, ExpiresUnix: s.expiry(tok), Scopes: scopes(tok)}
	if as != nil {
		return s.connectForge(ctx, *as, who, ft)
	}
	u, err := s.signIn(ctx, who, username)
	if err != nil {
		return nil, err
	}
	sess, err := s.issue(ctx, u)
	if err != nil {
		return nil, err
	}
	return s.forgeSignedIn(ctx, u.ID, sess, ft)
}

func scopes(tok *oauth2.Token) []string {
	sc, _ := tok.Extra("scope").(string)
	return strings.FieldsFunc(sc, func(r rune) bool { return r == ' ' || r == ',' })
}

// expiry is when tok expires on this service's clock, in unix seconds; zero
// never. oauth2 stamps Expiry from the wall clock, so expires_in is read
// instead when the forge sent one.
func (s *Service) expiry(tok *oauth2.Token) int64 {
	switch {
	case tok.ExpiresIn > 0:
		return s.now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	case !tok.Expiry.IsZero():
		return tok.Expiry.Unix()
	}
	return 0
}

func (s *Service) whoOnForge(ctx context.Context, host, token string) (signedInAs, error) {
	sess, err := s.forges.Host(host, forge.Token(token))
	if err != nil {
		return signedInAs{}, invalid("%v", err)
	}
	who, err := sess.Whoami(ctx)
	var refused *forge.CredentialError
	switch {
	case errors.As(err, &refused):
		return signedInAs{}, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("auth: %s does not accept that token", host))
	case err != nil:
		return signedInAs{}, connect.NewError(connect.CodeUnavailable, fmt.Errorf("auth: asking %s who the token is: %w", host, err))
	case who.Subject == "":
		return signedInAs{}, connect.NewError(connect.CodeUnavailable, fmt.Errorf("auth: %s named no account", host))
	}
	return signedInAs{issuer: host, subject: who.Subject, login: who.Login, email: who.Email}, nil
}

// signIn is the account named username, signed in by an identity standing in for
// its password: only one linked to it does. No sign-in makes an account; sign-up
// does.
func (s *Service) signIn(ctx context.Context, who signedInAs, username string) (user, error) {
	if username == "" {
		return user{}, invalid("a sign-in names the account it is for")
	}
	u, err := s.linkedTo(ctx, who.issuer, who.subject, username)
	switch {
	case errors.Is(err, ErrNotFound):
		return user{}, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("auth: that %s account is not linked to %s: sign in with its password and connect it first", who.issuer, username))
	case err != nil:
		return user{}, connect.NewError(connect.CodeUnavailable, err)
	case u.Disabled:
		return user{}, connect.NewError(connect.CodePermissionDenied, errors.New("auth: that account is disabled"))
	}
	return u, nil
}

func (s *Service) deviceStart(ctx context.Context, req *authv1.DeviceStartRequest) (*authv1.DeviceStartResponse, error) {
	p, err := s.resolve(ctx, req.GetProvider(), "")
	if err != nil {
		return nil, err
	}
	if !p.device {
		return nil, invalid("%s offers no device sign-in", p.id)
	}
	if err := s.withSecret(ctx, p); err != nil {
		return nil, err
	}
	da, err := p.oauth.DeviceAuth(oauthContext(ctx, p))
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("auth: starting a device sign-in on %s: %w", p.id, err))
	}
	// oauth2 stamps the expiry from the wall clock; it is kept on this
	// service's.
	ttl := pendingTTL
	if !da.Expiry.IsZero() {
		ttl = time.Until(da.Expiry)
	}
	expires := s.now().Add(ttl)
	handle, err := s.keys.seal(ctx, sealDevice, &authv1.DeviceRow{Provider: p.id, Interval: da.Interval, Expires: expires.UnixNano(), Username: req.GetUsername(), DeviceCode: da.DeviceCode})
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return &authv1.DeviceStartResponse{
		DeviceCode: handle, UserCode: da.UserCode, VerificationUri: da.VerificationURI,
		VerificationUriComplete: da.VerificationURIComplete, IntervalSeconds: da.Interval, ExpiresUnix: expires.Unix(),
	}, nil
}

func (s *Service) devicePoll(ctx context.Context, as *principal, req *authv1.DevicePollRequest) (*authv1.DevicePollResponse, error) {
	var row authv1.DeviceRow
	switch err := s.keys.open(ctx, sealDevice, req.GetDeviceCode(), &row); {
	case errors.Is(err, errSealed):
		return nil, invalid("no device sign-in is waiting on that code")
	case err != nil:
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if row.Provider != req.GetProvider() || s.now().UnixNano() >= row.Expires {
		return nil, invalid("that device sign-in has expired or is another provider's")
	}
	p, err := s.resolve(ctx, row.Provider, "")
	if err != nil {
		return nil, err
	}
	if err := s.withSecret(ctx, p); err != nil {
		return nil, err
	}
	bound := s.pollFor
	if bound == 0 {
		bound = pollFor
	}
	wait, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	tok, err := p.oauth.DeviceAccessToken(oauthContext(wait, p), &oauth2.DeviceAuthResponse{
		DeviceCode: row.DeviceCode, Interval: row.Interval, Expiry: time.Now().Add(time.Duration(row.Expires - s.now().UnixNano())),
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return &authv1.DevicePollResponse{Pending: true, IntervalSeconds: row.Interval}, nil
		}
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("auth: %s refused the device sign-in: %w", p.id, err))
	}
	signed, err := s.signInForge(ctx, as, p.forge, tok, row.Username)
	if err != nil {
		return nil, err
	}
	return &authv1.DevicePollResponse{SignedIn: signed}, nil
}
