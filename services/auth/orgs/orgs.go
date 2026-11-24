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
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/samyfodil/musql/boost"

	"github.com/google/uuid"

	"github.com/taubyte/tau/services/auth/txn"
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
// shares the orgs' namespace: one DNS label, since a generated name is spelled
// with the org's and the project's.
var validName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// NameRule is validName in words, for a refusal to say.
const NameRule = "lowercase letters, digits and '-', starting and ending with a letter or digit, at most 63"

// IsName says whether n, lower-cased, is a valid name.
func IsName(n string) bool { return validName.MatchString(strings.ToLower(n)) }

func name(kind, n string) (string, error) {
	n = strings.ToLower(n)
	if !validName.MatchString(n) {
		return "", fmt.Errorf("%w: a %s's name is %s", ErrInvalid, kind, NameRule)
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

// Orgs is the orgs half of auth's database.
type Orgs struct {
	db          *txn.DB
	clock       Clock
	credentials Credentials
}

func New(db *txn.DB, clock Clock, credentials Credentials) *Orgs {
	return &Orgs{db: db, clock: clock, credentials: credentials}
}

// Schema makes the orgs' tables.
var Schema = []string{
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

func (o *Orgs) ready(ctx context.Context) (bool, error) { return o.db.Made(ctx) }

func (o *Orgs) write(ctx context.Context, fn func(*boost.Tx) error) error {
	return o.db.Write(ctx, fn)
}

func (o *Orgs) now() int64 { return o.clock.Now().UnixNano() }

func newID() string { return uuid.Must(uuid.NewV7()).String() }

// PersonalID is the id of userID's personal org.
func PersonalID(userID string) string { return PersonalPrefix + userID }
