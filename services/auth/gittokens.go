package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"connectrpc.com/connect"

	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2/authv2connect"
)

// gittokens.go is a user's git host tokens (D48 to D50): auth keeps each one
// encrypted to every passkey key the account holds, so only a client holding one of
// the user's passkeys reads it; auth never holds a token in clear. The user adds
// their keys, uploads a token they encrypted, and reads theirs back; forge, over
// p2p, reads an account's keys and stores the token it redeemed at a git host,
// encrypted to them. Storing a token for a host replaces the one before it, and
// removing a key removes what was encrypted to it.

var gitTokenSchema = []string{
	`CREATE TABLE IF NOT EXISTS passkey_keys (
		id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		name TEXT NOT NULL,
		public_key BLOB NOT NULL,
		added INTEGER NOT NULL,
		UNIQUE (user_id, name)
	)`,
	`CREATE TABLE IF NOT EXISTS git_tokens (
		user_id TEXT NOT NULL,
		host TEXT NOT NULL,
		key_id TEXT NOT NULL,
		ciphertext BLOB NOT NULL,
		stored INTEGER NOT NULL,
		PRIMARY KEY (user_id, host, key_id)
	)`,
}

const (
	// passkeyKeySize is an X25519 public key's.
	passkeyKeySize = 32
	maxPasskeyKeys = 16
	maxKeyName     = 64
	maxSealedToken = 8 << 10
	maxHost        = 253
)

// gitHost is a git host's name, with a port when it is not the default.
var gitHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*(:[0-9]{1,5})?$`)

func hostOf(host string) (string, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if len(host) > maxHost || !gitHost.MatchString(host) {
		return "", invalid("%q is not a git host's name, e.g. github.com", host)
	}
	return host, nil
}

func keyName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > maxKeyName || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", invalid("a key's name is 1 to %d printable bytes", maxKeyName)
	}
	return name, nil
}

func (s *Service) addPasskeyKey(ctx context.Context, userID, name string, public []byte) (*authv2.PasskeyKey, error) {
	name, err := keyName(name)
	if err != nil {
		return nil, err
	}
	if len(public) != passkeyKeySize {
		return nil, invalid("a passkey key is an X25519 public key, %d bytes", passkeyKeySize)
	}
	k := &authv2.PasskeyKey{Id: newID(), Name: name, PublicKey: public, AddedUnix: s.now().Unix()}
	err = s.tables.Write(ctx, func(tx *sql.Tx) error {
		var held, named int
		if err := tx.QueryRowContext(ctx, `SELECT count(*), count(CASE WHEN name = ? THEN 1 END) FROM passkey_keys WHERE user_id = ?`, name, userID).Scan(&held, &named); err != nil {
			return err
		}
		switch {
		case named > 0:
			return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("auth: a key is already named %q", name))
		case held >= maxPasskeyKeys:
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("auth: an account holds at most %d passkey keys", maxPasskeyKeys))
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO passkey_keys (id, user_id, name, public_key, added) VALUES (?, ?, ?, ?, ?)`, k.Id, userID, k.Name, k.PublicKey, s.now().UnixNano())
		return err
	})
	if err != nil {
		return nil, err
	}
	return k, nil
}

func (s *Service) passkeyKeys(ctx context.Context, userID string) ([]*authv2.PasskeyKey, error) {
	if ok, err := s.made(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.tables.QueryContext(ctx, `SELECT id, name, public_key, added FROM passkey_keys WHERE user_id = ? ORDER BY added, name`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*authv2.PasskeyKey
	for rows.Next() {
		k := &authv2.PasskeyKey{}
		var added int64
		if err := rows.Scan(&k.Id, &k.Name, &k.PublicKey, &added); err != nil {
			return nil, err
		}
		k.AddedUnix = added / 1e9
		out = append(out, k)
	}
	return out, rows.Err()
}

var errNoKey = connect.NewError(connect.CodeNotFound, errors.New("auth: no such passkey key"))

func (s *Service) removePasskeyKey(ctx context.Context, userID, id string) error {
	if ok, err := s.made(ctx); err != nil {
		return err
	} else if !ok {
		return errNoKey
	}
	return s.tables.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM passkey_keys WHERE id = ? AND user_id = ?`, id, userID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, errNoKey)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM git_tokens WHERE user_id = ? AND key_id = ?`, userID, id)
		return err
	})
}

// storeGitToken replaces userID's token for host with sealed, which holds one
// ciphertext per passkey key of theirs it is encrypted to.
func (s *Service) storeGitToken(ctx context.Context, userID, host string, sealed []*authv2.SealedToken) (*authv2.GitToken, error) {
	host, err := hostOf(host)
	if err != nil {
		return nil, err
	}
	if len(sealed) == 0 {
		return nil, invalid("a token is stored encrypted to at least one passkey key")
	}
	seen := map[string]bool{}
	for _, t := range sealed {
		switch {
		case seen[t.GetKey()]:
			return nil, invalid("the token is encrypted to key %q twice", t.GetKey())
		case len(t.GetCiphertext()) == 0 || len(t.GetCiphertext()) > maxSealedToken:
			return nil, invalid("an encrypted token is 1 to %d bytes", maxSealedToken)
		}
		seen[t.GetKey()] = true
	}
	stored := s.now()
	err = s.tables.Write(ctx, func(tx *sql.Tx) error {
		for _, t := range sealed {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM passkey_keys WHERE id = ? AND user_id = ?`, t.GetKey(), userID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("auth: %q is not one of the account's passkey keys", t.GetKey()))
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM git_tokens WHERE user_id = ? AND host = ?`, userID, host); err != nil {
			return err
		}
		for _, t := range sealed {
			if _, err := tx.ExecContext(ctx, `INSERT INTO git_tokens (user_id, host, key_id, ciphertext, stored) VALUES (?, ?, ?, ?, ?)`, userID, host, t.GetKey(), t.GetCiphertext(), stored.UnixNano()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &authv2.GitToken{Host: host, Sealed: sealed, StoredUnix: stored.Unix()}, nil
}

var errNoToken = connect.NewError(connect.CodeNotFound, errors.New("auth: no token is held for that host"))

func (s *Service) gitToken(ctx context.Context, userID, host string) (*authv2.GitToken, error) {
	host, err := hostOf(host)
	if err != nil {
		return nil, err
	}
	if ok, err := s.made(ctx); err != nil {
		return nil, err
	} else if !ok {
		return nil, errNoToken
	}
	rows, err := s.tables.QueryContext(ctx, `SELECT key_id, ciphertext, stored FROM git_tokens WHERE user_id = ? AND host = ? ORDER BY key_id`, userID, host)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &authv2.GitToken{Host: host}
	for rows.Next() {
		t := &authv2.SealedToken{}
		var stored int64
		if err := rows.Scan(&t.Key, &t.Ciphertext, &stored); err != nil {
			return nil, err
		}
		out.Sealed, out.StoredUnix = append(out.Sealed, t), stored/1e9
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out.Sealed) == 0 {
		return nil, errNoToken
	}
	return out, nil
}

func (s *Service) gitTokens(ctx context.Context, userID string) ([]*authv2.GitToken, error) {
	if ok, err := s.made(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.tables.QueryContext(ctx, `SELECT host, max(stored) FROM git_tokens WHERE user_id = ? GROUP BY host ORDER BY host`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*authv2.GitToken
	for rows.Next() {
		t := &authv2.GitToken{}
		var stored int64
		if err := rows.Scan(&t.Host, &stored); err != nil {
			return nil, err
		}
		t.StoredUnix = stored / 1e9
		out = append(out, t)
	}
	return out, rows.Err()
}

// account is the user forge names, who must be one.
func (s *Service) account(ctx context.Context, id string) (user, error) {
	u, err := s.user(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return user{}, connect.NewError(connect.CodeNotFound, errors.New("auth: no such user"))
	}
	return u, err
}

// gitTokenHandler is the user's GitTokenService.
type gitTokenHandler struct{ s *Service }

var _ authv2connect.GitTokenServiceHandler = gitTokenHandler{}

func (h gitTokenHandler) me(ctx context.Context, req connect.AnyRequest) (string, error) {
	p, err := h.s.caller(ctx, req.Header())
	return p.user.ID, err
}

func (h gitTokenHandler) AddPasskeyKey(ctx context.Context, req *connect.Request[authv2.AddPasskeyKeyRequest]) (*connect.Response[authv2.PasskeyKey], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewGitTokenServiceClient, authv2connect.GitTokenServiceClient.AddPasskeyKey); sent {
		return res, err
	}
	me, err := h.me(ctx, req)
	if err != nil {
		return nil, err
	}
	k, err := h.s.addPasskeyKey(ctx, me, req.Msg.GetName(), req.Msg.GetPublicKey())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(k), nil
}

func (h gitTokenHandler) ListPasskeyKeys(ctx context.Context, req *connect.Request[authv2.ListPasskeyKeysRequest]) (*connect.Response[authv2.ListPasskeyKeysResponse], error) {
	me, err := h.me(ctx, req)
	if err != nil {
		return nil, err
	}
	ks, err := h.s.passkeyKeys(ctx, me)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.ListPasskeyKeysResponse{Keys: ks}), nil
}

func (h gitTokenHandler) RemovePasskeyKey(ctx context.Context, req *connect.Request[authv2.PasskeyKeyRequest]) (*connect.Response[authv2.Empty], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewGitTokenServiceClient, authv2connect.GitTokenServiceClient.RemovePasskeyKey); sent {
		return res, err
	}
	me, err := h.me(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := h.s.removePasskeyKey(ctx, me, req.Msg.GetId()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.Empty{}), nil
}

func (h gitTokenHandler) StoreGitToken(ctx context.Context, req *connect.Request[authv2.StoreGitTokenRequest]) (*connect.Response[authv2.GitToken], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewGitTokenServiceClient, authv2connect.GitTokenServiceClient.StoreGitToken); sent {
		return res, err
	}
	me, err := h.me(ctx, req)
	if err != nil {
		return nil, err
	}
	t, err := h.s.storeGitToken(ctx, me, req.Msg.GetHost(), req.Msg.GetSealed())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(t), nil
}

func (h gitTokenHandler) GetGitToken(ctx context.Context, req *connect.Request[authv2.GitTokenRequest]) (*connect.Response[authv2.GitToken], error) {
	me, err := h.me(ctx, req)
	if err != nil {
		return nil, err
	}
	t, err := h.s.gitToken(ctx, me, req.Msg.GetHost())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(t), nil
}

func (h gitTokenHandler) ListGitTokens(ctx context.Context, req *connect.Request[authv2.ListGitTokensRequest]) (*connect.Response[authv2.ListGitTokensResponse], error) {
	me, err := h.me(ctx, req)
	if err != nil {
		return nil, err
	}
	ts, err := h.s.gitTokens(ctx, me)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.ListGitTokensResponse{Tokens: ts}), nil
}

// forgeTokenHandler is forge's ForgeTokenService, served over p2p only.
type forgeTokenHandler struct{ s *Service }

var _ authv2connect.ForgeTokenServiceHandler = forgeTokenHandler{}

func (h forgeTokenHandler) PasskeyKeys(ctx context.Context, req *connect.Request[authv2.AccountKeysRequest]) (*connect.Response[authv2.ListPasskeyKeysResponse], error) {
	u, err := h.s.account(ctx, req.Msg.GetUser())
	if err != nil {
		return nil, err
	}
	ks, err := h.s.passkeyKeys(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.ListPasskeyKeysResponse{Keys: ks}), nil
}

func (h forgeTokenHandler) StoreGitToken(ctx context.Context, req *connect.Request[authv2.StoreAccountTokenRequest]) (*connect.Response[authv2.GitToken], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewForgeTokenServiceClient, authv2connect.ForgeTokenServiceClient.StoreGitToken); sent {
		return res, err
	}
	u, err := h.s.account(ctx, req.Msg.GetUser())
	if err != nil {
		return nil, err
	}
	t, err := h.s.storeGitToken(ctx, u.ID, req.Msg.GetHost(), req.Msg.GetSealed())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(t), nil
}
