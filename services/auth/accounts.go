package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/samyfodil/musql/boost"

	"connectrpc.com/connect"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/auth/password"
)

// accounts.go is the accounts half of auth's database (D86, D95, D100): users with
// their usernames and emails, passwords, the identities linked to them, API keys,
// revocations and the cloud's invites. One node writes it, so its UNIQUE
// constraints hold; every key is a generated text id (D93).
//
// AN IDENTITY IS NOT AN ACCOUNT (D103): a sign-in names its username, and a forge
// or OIDC identity stands in for the password of an account it is linked to. One
// identity may be linked to several accounts, so a link's key holds all three.
var accountsSchema = []string{
	`CREATE TABLE IF NOT EXISTS users (
		id TEXT PRIMARY KEY,
		username TEXT NOT NULL UNIQUE,
		email TEXT UNIQUE,
		role TEXT NOT NULL,
		disabled INTEGER NOT NULL,
		caps TEXT NOT NULL,
		created INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS passwords (
		user_id TEXT PRIMARY KEY,
		pepper TEXT NOT NULL,
		time INTEGER NOT NULL,
		memory_kib INTEGER NOT NULL,
		threads INTEGER NOT NULL,
		key_len INTEGER NOT NULL,
		salt BLOB NOT NULL,
		sum BLOB NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS links (
		issuer TEXT NOT NULL,
		subject TEXT NOT NULL,
		user_id TEXT NOT NULL,
		login TEXT NOT NULL,
		created INTEGER NOT NULL,
		PRIMARY KEY (issuer, subject, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS links_user ON links (user_id)`,
	`CREATE TABLE IF NOT EXISTS api_keys (
		id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		name TEXT NOT NULL,
		sum BLOB NOT NULL,
		created INTEGER NOT NULL,
		expires INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS api_keys_user ON api_keys (user_id)`,
	`CREATE TABLE IF NOT EXISTS revocations (
		kind TEXT NOT NULL,
		id TEXT NOT NULL,
		at INTEGER NOT NULL,
		expires INTEGER NOT NULL,
		PRIMARY KEY (kind, id)
	)`,
	`CREATE TABLE IF NOT EXISTS invites (
		id TEXT PRIMARY KEY,
		role TEXT NOT NULL,
		note TEXT NOT NULL,
		created_by TEXT NOT NULL,
		created INTEGER NOT NULL,
		expires INTEGER NOT NULL,
		redeemed_by TEXT NOT NULL
	)`,
}

// query is what a read runs on: the database, or a transaction.
type query interface {
	QueryRow(ctx context.Context, query string, args ...any) *boost.Row
	Query(ctx context.Context, query string, args ...any) (*boost.Rows, error)
}

const userColumns = `id, username, COALESCE(email, ''), role, disabled, caps, created`

func scanUser(r interface{ Scan(...any) error }) (user, error) {
	var u user
	var caps string
	if err := r.Scan(&u.ID, &u.Name, &u.Email, &u.Role, &u.Disabled, &caps, &u.Created); err != nil {
		return user{}, err
	}
	if caps != "" {
		u.Caps = strings.Split(caps, ",")
	}
	return u, nil
}

// made reports whether the tables exist; before the first write nothing is held.
func (s *Service) made(ctx context.Context) (bool, error) { return s.tables.Made(ctx) }

func (s *Service) userWhere(ctx context.Context, q query, where string, arg string) (user, error) {
	if ok, err := s.made(ctx); err != nil {
		return user{}, err
	} else if !ok {
		return user{}, ErrNotFound
	}
	u, err := scanUser(q.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE `+where, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return user{}, ErrNotFound
	}
	return u, err
}

type newUser struct {
	Name     string
	Email    string
	Role     string
	Caps     []string
	Password string
}

var ErrNotFound = errors.New("auth: not found")

var errNameTaken = connect.NewError(connect.CodeAlreadyExists, errors.New("auth: that name is taken"))

// insertUser writes an account within tx with its personal org, which claims its
// username in the namespace orgs share (D96, D97), and pw when it has one. A name
// or an email already held is refused.
func (s *Service) insertUser(ctx context.Context, tx *boost.Tx, n newUser, pw *password.Hash) (string, error) {
	n.Name, n.Email = strings.ToLower(n.Name), strings.ToLower(strings.TrimSpace(n.Email))
	if !validName.MatchString(n.Name) {
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("auth: a name is lowercase letters, digits, '.', '_' and '-', starting with a letter or digit"))
	}
	if a, ok := s.admin(); ok && a.Name == n.Name {
		return "", errNameTaken
	}
	if strings.ContainsAny(n.Email, "/ ") {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("auth: not an email address"))
	}
	var email any
	if n.Email != "" {
		email = n.Email
		var held int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM users WHERE email = ?`, n.Email).Scan(&held); err != nil {
			return "", err
		}
		if held > 0 {
			return "", connect.NewError(connect.CodeAlreadyExists, errors.New("auth: that email belongs to another account"))
		}
	}
	id := newID()
	switch err := s.orgs.InsertPersonal(ctx, tx, id, n.Name); {
	case errors.Is(err, orgs.ErrTaken):
		return "", errNameTaken
	case err != nil:
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO users (id, username, email, role, disabled, caps, created) VALUES (?, ?, ?, ?, 0, ?, ?)`,
		id, n.Name, email, n.Role, strings.Join(n.Caps, ","), s.now().UnixNano()); err != nil {
		return "", err
	}
	if pw != nil {
		if err := writePassword(ctx, tx, id, pw); err != nil {
			return "", err
		}
	}
	return id, nil
}

// create writes an account with its personal org.
func (s *Service) create(ctx context.Context, n newUser) (user, error) {
	var pw *password.Hash
	if n.Password != "" {
		var err error
		if pw, err = s.hashPassword(ctx, n.Password); err != nil {
			return user{}, err
		}
	}
	var id string
	err := s.tables.Write(ctx, func(tx *boost.Tx) error {
		var err error
		id, err = s.insertUser(ctx, tx, n, pw)
		return err
	})
	if err != nil {
		return user{}, err
	}
	return s.user(ctx, id)
}

// hashPassword is pw's hash under the cloud's pepper. It is made before the
// transaction that writes it opens: hashing is slow, and a transaction run again
// would make it again.
func (s *Service) hashPassword(ctx context.Context, pw string) (*password.Hash, error) {
	if err := password.Check(pw); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	name, pepper, err := s.keys.Pepper(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	release, err := s.hash(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	h, err := password.New(pw, name, pepper, s.cfg.Params)
	if err != nil {
		return nil, err
	}
	return &h, nil
}

func writePassword(ctx context.Context, tx *boost.Tx, id string, h *password.Hash) error {
	_, err := tx.Exec(ctx, `INSERT OR REPLACE INTO passwords (user_id, pepper, time, memory_kib, threads, key_len, salt, sum) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, h.Pepper, h.Params.Time, h.Params.Memory, h.Params.Threads, h.Params.KeyLen, h.Salt, h.Sum)
	return err
}

func (s *Service) setPassword(ctx context.Context, id, pw string) error {
	h, err := s.hashPassword(ctx, pw)
	if err != nil {
		return err
	}
	return s.tables.Write(ctx, func(tx *boost.Tx) error { return writePassword(ctx, tx, id, h) })
}

func (s *Service) passwordOf(ctx context.Context, id string) (password.Hash, error) {
	var h password.Hash
	var passes, memory, threads, keyLen int64
	err := s.tables.QueryRow(ctx, `SELECT pepper, time, memory_kib, threads, key_len, salt, sum FROM passwords WHERE user_id = ?`, id).
		Scan(&h.Pepper, &passes, &memory, &threads, &keyLen, &h.Salt, &h.Sum)
	if errors.Is(err, sql.ErrNoRows) {
		return password.Hash{}, ErrNotFound
	}
	h.Params.Time, h.Params.Memory, h.Params.Threads, h.Params.KeyLen = uint32(passes), uint32(memory), uint8(threads), uint32(keyLen)
	return h, err
}

// setField changes one of a user's columns.
func (s *Service) setField(ctx context.Context, id, column string, value any) error {
	return s.tables.Write(ctx, func(tx *boost.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE users SET `+column+` = ? WHERE id = ?`, value, id)
		return err
	})
}

// remove deletes an account with everything that is its: its password, links and
// API keys, its personal org and its places in other orgs. One it alone owns, and
// a personal org holding a project, keep it.
func (s *Service) remove(ctx context.Context, u user) error {
	return s.tables.Write(ctx, func(tx *boost.Tx) error {
		switch err := s.orgs.RemoveUser(ctx, tx, u.ID); {
		case errors.Is(err, orgs.ErrLastOwner):
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("auth: that user alone owns an org; give it another owner first"))
		case errors.Is(err, orgs.ErrNotEmpty):
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("auth: that user's personal org still holds a project"))
		case err != nil:
			return err
		}
		for _, stmt := range []string{
			`DELETE FROM users WHERE id = ?`,
			`DELETE FROM passwords WHERE user_id = ?`,
			`DELETE FROM links WHERE user_id = ?`,
			`DELETE FROM api_keys WHERE user_id = ?`,
			`DELETE FROM passkey_keys WHERE user_id = ?`,
			`DELETE FROM git_tokens WHERE user_id = ?`,
		} {
			if _, err := tx.Exec(ctx, stmt, u.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) list(ctx context.Context) ([]user, error) {
	var out []user
	if a, ok := s.admin(); ok {
		out = append(out, a)
	}
	if ok, err := s.made(ctx); err != nil || !ok {
		return out, err
	}
	rows, err := s.tables.Query(ctx, `SELECT `+userColumns+` FROM users ORDER BY created, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// link records that issuer's subject stands in for userID's password; linked
// again, the login is refreshed.
func (s *Service) link(ctx context.Context, userID, issuer, subject, login string) error {
	return s.tables.Write(ctx, func(tx *boost.Tx) error {
		_, err := tx.Exec(ctx, `INSERT OR REPLACE INTO links (issuer, subject, user_id, login, created) VALUES (?, ?, ?, ?, ?)`,
			issuer, subject, userID, login, s.now().UnixNano())
		return err
	})
}

// linkedTo is the account named username when issuer's subject is linked to it.
func (s *Service) linkedTo(ctx context.Context, issuer, subject, username string) (user, error) {
	if ok, err := s.made(ctx); err != nil {
		return user{}, err
	} else if !ok {
		return user{}, ErrNotFound
	}
	u, err := scanUser(s.tables.QueryRow(ctx, `SELECT u.id, u.username, COALESCE(u.email, ''), u.role, u.disabled, u.caps, u.created
		FROM links l JOIN users u ON u.id = l.user_id WHERE l.issuer = ? AND l.subject = ? AND u.username = ?`, issuer, subject, strings.ToLower(username)))
	if errors.Is(err, sql.ErrNoRows) {
		return user{}, ErrNotFound
	}
	return u, err
}

// linkedUsers is the ids of the active accounts issuer's subject is linked to.
func (s *Service) linkedUsers(ctx context.Context, issuer, subject string) ([]string, error) {
	if ok, err := s.made(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.tables.Query(ctx, `SELECT l.user_id FROM links l JOIN users u ON u.id = l.user_id
		WHERE l.issuer = ? AND l.subject = ? AND u.disabled = 0 ORDER BY l.created, l.user_id`, issuer, subject)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Service) links(ctx context.Context, id string) ([]*authv1.Link, error) {
	if ok, err := s.made(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.tables.Query(ctx, `SELECT issuer, subject, login FROM links WHERE user_id = ? ORDER BY created, issuer, subject`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*authv1.Link
	for rows.Next() {
		l := new(authv1.Link)
		if err := rows.Scan(&l.Issuer, &l.Subject, &l.Login); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Revocations are namespaced by what they revoke.
const (
	revokedAccess  = "access"
	revokedSession = "session"
	revokedAPIKey  = "apikey"
)

func (s *Service) revoked(ctx context.Context, kind, id string) (bool, error) {
	if ok, err := s.made(ctx); err != nil || !ok {
		return false, err
	}
	var n int
	err := s.tables.QueryRow(ctx, `SELECT count(*) FROM revocations WHERE kind = ? AND id = ?`, kind, id).Scan(&n)
	return n > 0, err
}

// revoke marks a credential revoked; expires says when the mark may be forgotten,
// since the credential stops verifying then anyway.
func (s *Service) revoke(ctx context.Context, kind, id string, expires int64) error {
	return s.tables.Write(ctx, func(tx *boost.Tx) error {
		_, err := tx.Exec(ctx, `INSERT OR IGNORE INTO revocations (kind, id, at, expires) VALUES (?, ?, ?, ?)`, kind, id, s.now().UnixNano(), expires)
		return err
	})
}

// signUp makes an account (D83, D84): its username, which names its personal org;
// its password; its email when given (D104); and, unless sign-up is open, the
// invite that lets it in, spent in the same transaction.
func (s *Service) signUp(ctx context.Context, m *authv1.SignUpRequest) (user, error) {
	pw, err := s.hashPassword(ctx, m.GetPassword())
	if err != nil {
		return user{}, err
	}
	var id string
	err = s.tables.Write(ctx, func(tx *boost.Tx) error {
		var err error
		if id, err = s.insertUser(ctx, tx, newUser{Name: m.GetUsername(), Email: m.GetEmail(), Role: roleMember, Caps: []string{capLogin, capAPIKey}}, pw); err != nil {
			return err
		}
		if m.GetInvite() == "" && s.cfg.SignUp == SignUpOpen {
			return nil
		}
		role, err := s.redeem(ctx, tx, m.GetInvite(), id)
		switch {
		case errors.Is(err, ErrNotFound) && m.GetInvite() == "":
			return connect.NewError(connect.CodePermissionDenied, errors.New("auth: this cloud is invite-only; ask an admin for an invite"))
		case errors.Is(err, ErrNotFound):
			return connect.NewError(connect.CodePermissionDenied, errors.New("auth: that invite is not valid"))
		case err != nil:
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE users SET role = ? WHERE id = ?`, role, id)
		return err
	})
	if err != nil {
		return user{}, err
	}
	return s.user(ctx, id)
}
