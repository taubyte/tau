// Package orgs is auth's orgs database (D95): orgs, and the namespace their names
// share with usernames (D88, D97); the spaces in them (D80, D94); who holds which
// role where (D81, D89); invitations (D85); and the projects in spaces, whose ids
// auth issues (D69, D73).
//
// The database is musql in Leader mode on a raft group of auth's nodes: one node
// writes, so its UNIQUE constraints are real, and a check made in a transaction
// holds until it commits. Every key is a generated text id, never a rowid, so two
// sides of a healed raft split never mistake two rows for one (D93).
package orgs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/samyfodil/musql/engine"
)

// PersonalPrefix starts a personal org's id, followed by its user's (D96).
const PersonalPrefix = "user-org-"

// DefaultSpace is the space every org starts with (D94).
const DefaultSpace = "default"

var (
	ErrNotFound  = errors.New("orgs: not found")
	ErrTaken     = errors.New("orgs: that name is taken")
	ErrForbidden = errors.New("orgs: the caller's role does not allow this")
	ErrPersonal  = errors.New("orgs: a personal org has its user alone")
	ErrNotEmpty  = errors.New("orgs: it still holds projects")
	ErrLastOwner = errors.New("orgs: an org keeps at least one owner")
	ErrLastSpace = errors.New("orgs: an org keeps at least one space")
	ErrMember    = errors.New("orgs: already a member")
	ErrInvalid   = errors.New("orgs: invalid")
)

// validName is an org's, a space's or a project's name, and a username, which
// shares the orgs' namespace.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func name(kind, n string) (string, error) {
	n = strings.ToLower(n)
	if !validName.MatchString(n) {
		return "", fmt.Errorf("%w: a %s's name is lowercase letters, digits, '.', '_' and '-', starting with a letter or digit, at most 64", ErrInvalid, kind)
	}
	return n, nil
}

// Role is a member's role in an org or a space; a higher one allows all a lower
// one does. Its values are OrgRole's on the wire.
type Role int

const (
	None Role = iota
	Viewer
	Contributor
	Admin
	Owner
)

var roleNames = []string{"", "viewer", "contributor", "admin", "owner"}

func (r Role) String() string { return roleNames[r] }

func (r Role) valid() bool { return r > None && r <= Owner }

func roleOf(s string) Role {
	for i, n := range roleNames {
		if n == s && i > 0 {
			return Role(i)
		}
	}
	return None
}

// Clock is what the orgs read the time from.
type Clock interface {
	Now() time.Time
}

// Orgs is the orgs database.
type Orgs struct {
	db    *sql.DB
	clock Clock

	// made is set once the tables exist, which the first write makes on the leader
	// and the log brings to the others.
	made atomic.Bool
}

func New(db *sql.DB, clock Clock) *Orgs {
	return &Orgs{db: db, clock: clock}
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS orgs (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL UNIQUE,
		created INTEGER NOT NULL,
		created_by TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS spaces (
		id TEXT PRIMARY KEY,
		org_id TEXT NOT NULL,
		name TEXT NOT NULL,
		created INTEGER NOT NULL,
		UNIQUE (org_id, name)
	)`,
	`CREATE TABLE IF NOT EXISTS org_members (
		org_id TEXT NOT NULL,
		user_id TEXT NOT NULL,
		role TEXT NOT NULL,
		added INTEGER NOT NULL,
		added_by TEXT NOT NULL,
		PRIMARY KEY (org_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS org_members_user ON org_members (user_id)`,
	`CREATE TABLE IF NOT EXISTS space_members (
		space_id TEXT NOT NULL,
		user_id TEXT NOT NULL,
		role TEXT NOT NULL,
		added INTEGER NOT NULL,
		added_by TEXT NOT NULL,
		PRIMARY KEY (space_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS space_members_user ON space_members (user_id)`,
	`CREATE TABLE IF NOT EXISTS invitations (
		id TEXT PRIMARY KEY,
		org_id TEXT NOT NULL,
		space_id TEXT NOT NULL,
		user_id TEXT NOT NULL,
		role TEXT NOT NULL,
		created INTEGER NOT NULL,
		created_by TEXT NOT NULL,
		UNIQUE (org_id, space_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS invitations_user ON invitations (user_id)`,
	`CREATE TABLE IF NOT EXISTS projects (
		id TEXT PRIMARY KEY,
		space_id TEXT NOT NULL,
		name TEXT NOT NULL,
		created INTEGER NOT NULL,
		created_by TEXT NOT NULL,
		UNIQUE (space_id, name)
	)`,
}

// ready reports whether the tables exist yet. Before the first write made them,
// every read is of nothing.
func (o *Orgs) ready(ctx context.Context) (bool, error) {
	if o.made.Load() {
		return true, nil
	}
	var n int
	if err := o.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'projects'`).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		o.made.Store(true)
	}
	return n > 0, nil
}

// busyTries is how many times a write is run again when another commit landed
// while it was open.
const busyTries = 5

// write runs fn in one transaction, the tables made first when they are not yet.
// Run on any node but the writer, it fails with replication.ErrNotWriter.
func (o *Orgs) write(ctx context.Context, fn func(*sql.Tx) error) error {
	ok, err := o.ready(ctx)
	if err != nil {
		return err
	}
	if !ok {
		if err := o.tx(ctx, func(tx *sql.Tx) error {
			for _, stmt := range schema {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("orgs: making the tables: %w", err)
		}
		o.made.Store(true)
	}
	return o.tx(ctx, fn)
}

func (o *Orgs) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	var err error
	for range busyTries {
		if err = o.once(ctx, fn); !errors.Is(err, engine.ErrBusy) {
			return err
		}
	}
	return err
}

func (o *Orgs) once(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

func (o *Orgs) now() int64 { return o.clock.Now().UnixNano() }

func newID() string { return uuid.Must(uuid.NewV7()).String() }

// PersonalID is the id of userID's personal org.
func PersonalID(userID string) string { return PersonalPrefix + userID }
