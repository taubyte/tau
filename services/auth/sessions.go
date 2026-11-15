package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/samyfodil/musql/boost"

	"connectrpc.com/connect"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/token"
)

// sessions.go is the credentials auth issues: access tokens, refresh tokens
// and API tokens.
//
// AN ACCESS TOKEN is a short-lived JWT any node verifies (package token). It
// names its user and nothing else; the role is read at verification, so a
// demotion or a disable takes effect at once on every node that has seen it.
//
// A REFRESH TOKEN is its session, sealed (seal.go, D101): issuing and refreshing
// write nothing, and any node opens it. It is not rotated on use; its lifetime
// is the bound instead — DefaultRefreshTTL — and a sign-out is a revocation of
// the session's id that every node consults.
//
// AN API TOKEN is an opaque random value, shown once and stored as SHA-256.
// It carries its id in the clear, so the row is found without a scan and the
// digest compared in constant time.
//
// No credential is ever stored. A revocation is a write, and a node that has
// not yet received it still honours the credential until it does; an access
// token's lifetime bounds that for access, the replication delay for the rest.

const (
	refreshPrefix = "taur_"
	apiKeyPrefix  = "tau_"
	apiKeyIDLen   = 24
)

var errUnauthenticated = connect.NewError(connect.CodeUnauthenticated, errors.New("auth: sign in again"))

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// issue starts a session for u. The refresh token is taur_<the session sealed>.
func (s *Service) issue(ctx context.Context, u user) (*authv1.Session, error) {
	now := s.now()
	expires := now.Add(s.cfg.RefreshTTL)
	row := &authv1.SessionRow{Id: randomToken(), User: u.ID, Created: now.UnixNano(), Expires: expires.UnixNano()}
	sealed, err := s.keys.seal(ctx, sealSession, row)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	sess, err := s.access(ctx, u, row.Id, expires)
	if err != nil {
		return nil, err
	}
	sess.RefreshToken, sess.RefreshExpiresUnix = refreshPrefix+sealed, expires.Unix()
	return sess, nil
}

// access mints an access token for u's session sid; it never outlives the
// session.
func (s *Service) access(ctx context.Context, u user, sid string, until time.Time) (*authv1.Session, error) {
	signer, err := s.keys.Signer(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	now := s.now()
	exp := now.Add(s.cfg.AccessTTL)
	if exp.After(until) {
		exp = until
	}
	raw, err := signer.Sign(token.Claims{Subject: u.ID, ID: newID(), Issued: now, Expires: exp, Session: sid})
	if err != nil {
		return nil, err
	}
	p, err := s.toProto(ctx, u)
	if err != nil {
		return nil, err
	}
	return &authv1.Session{AccessToken: raw, AccessExpiresUnix: exp.Unix(), User: p}, nil
}

type principal struct {
	user    user
	tokenID string
	apiKey  bool
	expires int64 // unix nanoseconds; zero never
	// session is the session an access token was minted from.
	session string
}

func (s *Service) verify(ctx context.Context, raw string) (principal, error) {
	var p principal
	var err error
	if strings.HasPrefix(raw, apiKeyPrefix) {
		p, err = s.verifyAPIKey(ctx, raw)
	} else {
		p, err = s.verifyAccess(ctx, raw)
	}
	if err != nil {
		return principal{}, err
	}
	u, err := s.active(ctx, p.user.ID)
	switch {
	case errors.Is(err, ErrNotFound):
		return principal{}, errUnauthenticated
	case err != nil:
		return principal{}, connect.NewError(connect.CodeUnavailable, err)
	}
	p.user = u
	return p, nil
}

func (s *Service) verifyAccess(ctx context.Context, raw string) (principal, error) {
	v, err := token.NewVerifier(s.cfg.Issuer, s.keys, s.now)
	if err != nil {
		return principal{}, err
	}
	c, err := v.Verify(ctx, raw)
	if err != nil {
		return principal{}, errUnauthenticated
	}
	revoked, err := s.revoked(ctx, revokedAccess, c.ID)
	if err != nil {
		return principal{}, connect.NewError(connect.CodeUnavailable, err)
	}
	if revoked {
		return principal{}, errUnauthenticated
	}
	// THE SESSION IS CHECKED TOO, so retiring one (a sign-out)
	// ends every access token minted from it, not only the one presented.
	if c.Session != "" {
		if revoked, err = s.revoked(ctx, revokedSession, c.Session); err != nil {
			return principal{}, connect.NewError(connect.CodeUnavailable, err)
		}
		if revoked {
			return principal{}, errUnauthenticated
		}
	}
	return principal{user: user{ID: c.Subject}, tokenID: c.ID, expires: c.Expires.UnixNano(), session: c.Session}, nil
}

// splitAPIKey reads tau_<id>_<secret>.
func splitAPIKey(raw string) (string, bool) {
	rest, ok := strings.CutPrefix(raw, apiKeyPrefix)
	if !ok || len(rest) < apiKeyIDLen+2 || rest[apiKeyIDLen] != '_' {
		return "", false
	}
	id := rest[:apiKeyIDLen]
	if _, err := hex.DecodeString(id); err != nil {
		return "", false
	}
	return id, true
}

func (s *Service) verifyAPIKey(ctx context.Context, raw string) (principal, error) {
	id, ok := splitAPIKey(raw)
	if !ok {
		return principal{}, errUnauthenticated
	}
	row, err := s.apiKey(ctx, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return principal{}, errUnauthenticated
	case err != nil:
		return principal{}, connect.NewError(connect.CodeUnavailable, err)
	}
	sum := sha256.Sum256([]byte(raw))
	if subtle.ConstantTimeCompare(sum[:], row.sum) != 1 {
		return principal{}, errUnauthenticated
	}
	if row.expires != 0 && s.now().UnixNano() >= row.expires {
		return principal{}, errUnauthenticated
	}
	revoked, err := s.revoked(ctx, revokedAPIKey, id)
	if err != nil {
		return principal{}, connect.NewError(connect.CodeUnavailable, err)
	}
	if revoked {
		return principal{}, errUnauthenticated
	}
	u, err := s.user(ctx, row.user)
	if err == nil && !u.can(capAPIKey) {
		return principal{}, errUnauthenticated
	}
	return principal{user: user{ID: row.user}, tokenID: id, apiKey: true, expires: row.expires}, nil
}

// opened is the session a refresh token seals; errUnauthenticated when it is not
// one.
func (s *Service) opened(ctx context.Context, raw string) (*authv1.SessionRow, error) {
	row := new(authv1.SessionRow)
	sealed, ok := strings.CutPrefix(raw, refreshPrefix)
	if !ok {
		return row, errUnauthenticated
	}
	switch err := s.keys.open(ctx, sealSession, sealed, row); {
	case errors.Is(err, errSealed):
		return row, errUnauthenticated
	case err != nil:
		return row, connect.NewError(connect.CodeUnavailable, err)
	}
	return row, nil
}

// session is the live session raw seals: not expired, not revoked.
func (s *Service) session(ctx context.Context, raw string) (*authv1.SessionRow, error) {
	row, err := s.opened(ctx, raw)
	if err != nil {
		return row, err
	}
	if s.now().UnixNano() >= row.Expires {
		return row, errUnauthenticated
	}
	revoked, err := s.revoked(ctx, revokedSession, row.Id)
	if err != nil {
		return row, connect.NewError(connect.CodeUnavailable, err)
	}
	if revoked {
		return row, errUnauthenticated
	}
	return row, nil
}

func (s *Service) refresh(ctx context.Context, raw string) (*authv1.Session, error) {
	row, err := s.session(ctx, raw)
	if err != nil {
		return nil, err
	}
	u, err := s.active(ctx, row.User)
	if err != nil {
		return nil, errUnauthenticated
	}
	sess, err := s.access(ctx, u, row.Id, time.Unix(0, row.Expires))
	if err != nil {
		return nil, err
	}
	sess.RefreshToken, sess.RefreshExpiresUnix = raw, row.Expires/1e9
	return sess, nil
}

// logout revokes the session raw seals. A token that is not one signs nothing
// out, and is not an error.
func (s *Service) logout(ctx context.Context, raw string) error {
	row, err := s.opened(ctx, raw)
	switch {
	case errors.Is(err, errUnauthenticated):
		return nil
	case err != nil:
		return err
	}
	return s.revoke(ctx, revokedSession, row.Id, row.Expires)
}

// apiKeyRow is an API token as kept: its secret's SHA-256, never the secret.
type apiKeyRow struct {
	id, user, name   string
	sum              []byte
	created, expires int64
}

func (r apiKeyRow) proto() *authv1.Token {
	t := &authv1.Token{Id: r.id, Name: r.name, User: r.user, CreatedUnix: r.created / 1e9}
	if r.expires != 0 {
		t.ExpiresUnix = r.expires / 1e9
	}
	return t
}

const apiKeyColumns = `id, user_id, name, sum, created, expires FROM api_keys`

func scanAPIKey(r interface{ Scan(...any) error }) (apiKeyRow, error) {
	var k apiKeyRow
	err := r.Scan(&k.id, &k.user, &k.name, &k.sum, &k.created, &k.expires)
	return k, err
}

func (s *Service) apiKey(ctx context.Context, id string) (apiKeyRow, error) {
	if ok, err := s.made(ctx); err != nil {
		return apiKeyRow{}, err
	} else if !ok {
		return apiKeyRow{}, ErrNotFound
	}
	k, err := scanAPIKey(s.tables.QueryRow(ctx, `SELECT `+apiKeyColumns+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return apiKeyRow{}, ErrNotFound
	}
	return k, err
}

func (s *Service) createAPIKey(ctx context.Context, u user, name string, ttl time.Duration) (*authv1.Token, error) {
	if !u.can(capAPIKey) {
		return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("auth: %s may not hold API tokens", u.Name))
	}
	if len(name) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("auth: a token name is at most 128 bytes"))
	}
	id := newID()[:apiKeyIDLen]
	raw := apiKeyPrefix + id + "_" + randomToken()
	sum := sha256.Sum256([]byte(raw))
	now := s.now()
	k := apiKeyRow{id: id, user: u.ID, name: name, sum: sum[:], created: now.UnixNano()}
	if ttl > 0 {
		k.expires = now.Add(ttl).UnixNano()
	}
	if err := s.tables.Write(ctx, func(tx *boost.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO api_keys (id, user_id, name, sum, created, expires) VALUES (?, ?, ?, ?, ?, ?)`, k.id, k.user, k.name, k.sum, k.created, k.expires)
		return err
	}); err != nil {
		return nil, err
	}
	t := k.proto()
	t.Secret = raw
	return t, nil
}

func (s *Service) listAPIKeys(ctx context.Context, userID string) ([]*authv1.Token, error) {
	if ok, err := s.made(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.tables.Query(ctx, `SELECT `+apiKeyColumns+` WHERE user_id = ?
		AND NOT EXISTS (SELECT 1 FROM revocations r WHERE r.kind = ? AND r.id = api_keys.id) ORDER BY created, id`, userID, revokedAPIKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*authv1.Token
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k.proto())
	}
	return out, rows.Err()
}

// revokeAPIKey revokes an API token; by is who asks, and must own it or be an
// admin.
func (s *Service) revokeAPIKey(ctx context.Context, by user, id string) error {
	k, err := s.apiKey(ctx, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("auth: no such token"))
	case err != nil:
		return err
	}
	if k.user != by.ID && by.Role != roleAdmin {
		return connect.NewError(connect.CodeNotFound, errors.New("auth: no such token"))
	}
	return s.revoke(ctx, revokedAPIKey, id, k.expires)
}
