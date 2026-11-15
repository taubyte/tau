package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/oauth2"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
)

// The cloud keeps no forge credential: a forge sign-in returns it to the client, and
// Renew refreshes it with this cloud's OAuth app, whose secret only the cloud holds.

// connectForge links the forge identity to the caller, whichever other accounts
// it is linked to (D103), so a later sign-in as them can use it in place of their
// password. The caller's session is untouched.
func (s *Service) connectForge(ctx context.Context, as principal, who signedInAs, ft *authv1.ForgeToken) (*authv1.SignedIn, error) {
	if err := s.link(ctx, as.user.ID, who.issuer, who.subject, who.login); err != nil {
		return nil, err
	}
	return s.forgeSignedIn(ctx, as.user.ID, nil, ft)
}

// forgeSignedIn is a forge sign-in's answer for userID: sess, and ft with its
// description.
func (s *Service) forgeSignedIn(ctx context.Context, userID string, sess *authv1.Session, ft *authv1.ForgeToken) (*authv1.SignedIn, error) {
	c, err := s.describe(ctx, userID, ft)
	if err != nil {
		return nil, err
	}
	return &authv1.SignedIn{Session: sess, Forge: ft, Connection: c}, nil
}

// describe is ft as a client is told about it, and whether its forge account
// signs in as userID, or only as other accounts.
func (s *Service) describe(ctx context.Context, userID string, ft *authv1.ForgeToken) (*authv1.Connection, error) {
	d := &authv1.Connection{
		Host: ft.GetHost(), Subject: ft.GetSubject(), Login: ft.GetLogin(), ExpiresUnix: ft.GetExpiresUnix(),
		Scopes: ft.GetScopes(), Refreshable: ft.GetRefreshToken() != "",
	}
	ids, err := s.linkedUsers(ctx, ft.GetHost(), ft.GetSubject())
	switch {
	case err != nil:
		return nil, connect.NewError(connect.CodeUnavailable, err)
	case slices.Contains(ids, userID):
		d.SignIn = authv1.SignInLink_SIGN_IN_LINK_THIS_USER
	case len(ids) > 0:
		d.SignIn = authv1.SignInLink_SIGN_IN_LINK_OTHER_USER
	}
	return d, nil
}

func (s *Service) renew(ctx context.Context, host, refreshToken string) (*authv1.ForgeToken, error) {
	if refreshToken == "" {
		return nil, invalid("no refresh token")
	}
	p, err := s.resolve(ctx, host, "")
	if err != nil || p.forge == "" {
		return nil, errReconnect(host, "cannot be renewed by this cloud", nil)
	}
	if err := s.withSecret(ctx, p); err != nil {
		return nil, err
	}
	tok, err := p.oauth.TokenSource(oauthContext(ctx, p), &oauth2.Token{RefreshToken: refreshToken, Expiry: time.Unix(1, 0)}).Token()
	if err != nil {
		return nil, errReconnect(host, "was refused renewal by the forge (its refresh token was revoked, or rotated by another renewal)", err)
	}
	n := &authv1.ForgeToken{Host: host, AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, TokenType: tok.Type(), ExpiresUnix: s.expiry(tok), Scopes: scopes(tok)}
	// A forge that does not rotate its refresh token keeps the old one.
	if n.RefreshToken == "" {
		n.RefreshToken = refreshToken
	}
	return n, nil
}

// errReconnect is a credential that only signing in with the forge again
// fixes, said in the words the caller acts on.
func errReconnect(host, why string, cause error) error {
	msg := fmt.Sprintf("auth: the %s credential %s: reconnect %s (tau forge connect %s)", host, why, host, host)
	if cause != nil {
		msg += ": " + cause.Error()
	}
	return connect.NewError(connect.CodeFailedPrecondition, errors.New(msg))
}
