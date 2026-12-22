package orgs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/samyfodil/musql/boost"
)

// Org is an org as one caller sees it.
type Org struct {
	ID       string
	Name     string
	Personal bool
	// Role is the caller's in the org; None when they hold a role in a space of it
	// only.
	Role    Role
	Created int64
}

type Space struct {
	ID   string
	Org  string
	Name string
	// Role is the one that applies to the caller in the space (D89).
	Role    Role
	Created int64
}

// Member is a user's role in an org, or in one of its spaces when Space is set.
type Member struct {
	Org      string
	Space    string
	User     string
	Username string
	Role     Role
	Added    int64
}

type Invitation struct {
	ID       string
	Org      string
	Space    string
	User     string
	Username string
	Role     Role
	By       string
	Created  int64
}

type Project struct {
	ID        string
	Org       string
	Space     string
	Name      string
	CreatedBy string
	Created   int64
}

// query is what reads run on: the database, or a transaction.
type query interface {
	QueryRow(ctx context.Context, query string, args ...any) *boost.Row
	Query(ctx context.Context, query string, args ...any) (*boost.Rows, error)
}

type org struct {
	id, name string
	created  int64
}

func (g org) personal() bool { return strings.HasPrefix(g.id, PersonalPrefix) }

func orgNamed(ctx context.Context, q query, n string) (org, error) {
	g := org{name: strings.ToLower(n)}
	err := q.QueryRow(ctx, `SELECT id, created FROM orgs WHERE name = ?`, g.name).Scan(&g.id, &g.created)
	if errors.Is(err, sql.ErrNoRows) {
		return org{}, ErrNotFound
	}
	return g, err
}

type space struct {
	id, name string
	created  int64
}

func spaceNamed(ctx context.Context, q query, orgID, n string) (space, error) {
	s := space{name: strings.ToLower(n)}
	err := q.QueryRow(ctx, `SELECT id, created FROM spaces WHERE org_id = ? AND name = ?`, orgID, s.name).Scan(&s.id, &s.created)
	if errors.Is(err, sql.ErrNoRows) {
		return space{}, ErrNotFound
	}
	return s, err
}

func roleIn(ctx context.Context, q query, table, column, id, user string) (Role, error) {
	var r string
	err := q.QueryRow(ctx, `SELECT role FROM `+table+` WHERE `+column+` = ? AND user_id = ?`, id, user).Scan(&r)
	if errors.Is(err, sql.ErrNoRows) {
		return None, nil
	}
	return roleOf(r), err
}

func orgRole(ctx context.Context, q query, orgID, user string) (Role, error) {
	return roleIn(ctx, q, "org_members", "org_id", orgID, user)
}

func spaceRole(ctx context.Context, q query, spaceID, user string) (Role, error) {
	return roleIn(ctx, q, "space_members", "space_id", spaceID, user)
}

// applies is the role that applies to user in a space: the higher of the org's
// and the space's (D89).
func applies(ctx context.Context, q query, orgID, spaceID, user string) (Role, error) {
	o, err := orgRole(ctx, q, orgID, user)
	if err != nil {
		return None, err
	}
	s, err := spaceRole(ctx, q, spaceID, user)
	if err != nil {
		return None, err
	}
	return max(o, s), nil
}

// sees reports whether user holds any role in the org or a space of it. An org
// the caller cannot see is not found, rather than forbidden, so a name is not
// confirmed to someone outside it.
func sees(ctx context.Context, q query, orgID, user string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM org_members WHERE org_id = ? AND user_id = ?) +
		(SELECT count(*) FROM space_members m JOIN spaces s ON s.id = m.space_id WHERE s.org_id = ? AND m.user_id = ?)`,
		orgID, user, orgID, user).Scan(&n)
	return n > 0, err
}

// userNamed is the user holding username: the one whose personal org is named so.
func userNamed(ctx context.Context, q query, username string) (string, error) {
	g, err := orgNamed(ctx, q, username)
	if err != nil {
		return "", err
	}
	if !g.personal() {
		return "", fmt.Errorf("%w: no user is named %s", ErrNotFound, g.name)
	}
	return strings.TrimPrefix(g.id, PersonalPrefix), nil
}

// usernameExpr is a member's username, read off their personal org; empty for a
// user who has none.
const usernameExpr = `COALESCE((SELECT name FROM orgs WHERE id = '` + PersonalPrefix + `' || user_id), '')`

func (o *Orgs) insertOrg(ctx context.Context, tx *boost.Tx, id, n, by string) error {
	switch _, err := orgNamed(ctx, tx, n); {
	case err == nil:
		return ErrTaken
	case !errors.Is(err, ErrNotFound):
		return err
	}
	now := o.now()
	if _, err := tx.Exec(ctx, `INSERT INTO orgs (id, name, created, created_by) VALUES (?, ?, ?, ?)`, id, n, now, by); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO org_members (org_id, user_id, role, added, added_by) VALUES (?, ?, ?, ?, ?)`, id, by, Owner.String(), now, by); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO spaces (id, org_id, name, created) VALUES (?, ?, ?, ?)`, newID(), id, DefaultSpace, now)
	return err
}

// InsertPersonal makes user's personal org within tx, which writes the account
// too: the username's claim and the account land together or not at all.
func (o *Orgs) InsertPersonal(ctx context.Context, tx *boost.Tx, user, username string) error {
	n, err := name("user", username)
	if err != nil {
		return err
	}
	if user == "" {
		return fmt.Errorf("%w: a personal org needs its user", ErrInvalid)
	}
	return o.insertOrg(ctx, tx, PersonalID(user), n, user)
}

// RemoveUser takes user out of every org and space within tx, which deletes the
// account, and deletes their personal org. An org they alone own, and a personal
// org still holding a project, keep the account.
func (o *Orgs) RemoveUser(ctx context.Context, tx *boost.Tx, user string) error {
	personal := PersonalID(user)
	var alone int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM org_members m WHERE m.user_id = ? AND m.role = ? AND m.org_id <> ?
		AND (SELECT count(*) FROM org_members o WHERE o.org_id = m.org_id AND o.role = ?) = 1`,
		user, Owner.String(), personal, Owner.String()).Scan(&alone); err != nil {
		return err
	}
	if alone > 0 {
		return ErrLastOwner
	}
	n, err := projectsIn(ctx, tx, `space_id IN (SELECT id FROM spaces WHERE org_id = ?)`, personal)
	if err != nil {
		return err
	}
	if n > 0 {
		return ErrNotEmpty
	}
	for _, stmt := range []string{
		`DELETE FROM space_members WHERE user_id = ?1 OR space_id IN (SELECT id FROM spaces WHERE org_id = ?2)`,
		`DELETE FROM invitations WHERE user_id = ?1 OR org_id = ?2`,
		`DELETE FROM org_members WHERE user_id = ?1 OR org_id = ?2`,
		`DELETE FROM spaces WHERE org_id = ?2`,
		`DELETE FROM orgs WHERE id = ?2`,
	} {
		if _, err := tx.Exec(ctx, stmt, user, personal); err != nil {
			return err
		}
	}
	return nil
}

// CreateOrg makes an org owned by caller.
func (o *Orgs) CreateOrg(ctx context.Context, caller, orgName string) (Org, error) {
	n, err := name("org", orgName)
	if err != nil {
		return Org{}, err
	}
	if err := o.write(ctx, func(tx *boost.Tx) error { return o.insertOrg(ctx, tx, newID(), n, caller) }); err != nil {
		return Org{}, err
	}
	return o.orgFor(ctx, caller, n)
}

func (o *Orgs) orgFor(ctx context.Context, caller, n string) (Org, error) {
	g, err := orgNamed(ctx, o.db, n)
	if err != nil {
		return Org{}, err
	}
	r, err := orgRole(ctx, o.db, g.id, caller)
	if err != nil {
		return Org{}, err
	}
	return Org{ID: g.id, Name: g.name, Personal: g.personal(), Role: r, Created: g.created}, nil
}

// Orgs is every org caller holds a role in, or a role in a space of.
func (o *Orgs) Orgs(ctx context.Context, caller string) ([]Org, error) {
	if ok, err := o.ready(ctx); !ok || err != nil {
		return nil, err
	}
	rows, err := o.db.Query(ctx, `SELECT g.id, g.name, g.created, COALESCE(m.role, '') FROM orgs g
		LEFT JOIN org_members m ON m.org_id = g.id AND m.user_id = ?
		WHERE m.user_id IS NOT NULL OR EXISTS (
			SELECT 1 FROM space_members sm JOIN spaces s ON s.id = sm.space_id WHERE s.org_id = g.id AND sm.user_id = ?)
		ORDER BY g.name`, caller, caller)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Org
	for rows.Next() {
		var g org
		var r string
		if err := rows.Scan(&g.id, &g.name, &g.created, &r); err != nil {
			return nil, err
		}
		out = append(out, Org{ID: g.id, Name: g.name, Personal: g.personal(), Role: roleOf(r), Created: g.created})
	}
	return out, rows.Err()
}

// visible is the org named n when caller sees it, else ErrNotFound.
func visible(ctx context.Context, q query, caller, n string) (org, error) {
	g, err := orgNamed(ctx, q, n)
	if err != nil {
		return org{}, err
	}
	ok, err := sees(ctx, q, g.id, caller)
	if err != nil {
		return org{}, err
	}
	if !ok {
		return org{}, ErrNotFound
	}
	return g, nil
}

// atLeast fails with ErrForbidden unless have is want or higher.
func atLeast(have, want Role) error {
	if have < want {
		return fmt.Errorf("%w: it takes %s, and the caller is %s", ErrForbidden, want, roleOrNone(have))
	}
	return nil
}

func roleOrNone(r Role) string {
	if r == None {
		return "no member"
	}
	return r.String()
}

func projectsIn(ctx context.Context, q query, where string, arg string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM projects WHERE `+where, arg).Scan(&n)
	return n, err
}

// DeleteOrg deletes an org its owner names, once it holds no project; a personal
// org is never deleted.
func (o *Orgs) DeleteOrg(ctx context.Context, caller, orgName string) error {
	return o.write(ctx, func(tx *boost.Tx) error {
		g, err := visible(ctx, tx, caller, orgName)
		if err != nil {
			return err
		}
		if g.personal() {
			return ErrPersonal
		}
		r, err := orgRole(ctx, tx, g.id, caller)
		if err != nil {
			return err
		}
		if err := atLeast(r, Owner); err != nil {
			return err
		}
		n, err := projectsIn(ctx, tx, `space_id IN (SELECT id FROM spaces WHERE org_id = ?)`, g.id)
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrNotEmpty
		}
		for _, stmt := range []string{
			`DELETE FROM invitations WHERE org_id = ?`,
			`DELETE FROM space_members WHERE space_id IN (SELECT id FROM spaces WHERE org_id = ?)`,
			`DELETE FROM spaces WHERE org_id = ?`,
			`DELETE FROM org_members WHERE org_id = ?`,
			`DELETE FROM orgs WHERE id = ?`,
		} {
			if _, err := tx.Exec(ctx, stmt, g.id); err != nil {
				return err
			}
		}
		return nil
	})
}

// CreateSpace makes a space in an org, which takes an admin of the org.
func (o *Orgs) CreateSpace(ctx context.Context, caller, orgName, spaceName string) (Space, error) {
	n, err := name("space", spaceName)
	if err != nil {
		return Space{}, err
	}
	var out Space
	err = o.write(ctx, func(tx *boost.Tx) error {
		g, err := visible(ctx, tx, caller, orgName)
		if err != nil {
			return err
		}
		r, err := orgRole(ctx, tx, g.id, caller)
		if err != nil {
			return err
		}
		if err := atLeast(r, Admin); err != nil {
			return err
		}
		switch _, err := spaceNamed(ctx, tx, g.id, n); {
		case err == nil:
			return ErrTaken
		case !errors.Is(err, ErrNotFound):
			return err
		}
		out = Space{ID: newID(), Org: g.name, Name: n, Role: r, Created: o.now()}
		_, err = tx.Exec(ctx, `INSERT INTO spaces (id, org_id, name, created) VALUES (?, ?, ?, ?)`, out.ID, g.id, n, out.Created)
		return err
	})
	return out, err
}

// Spaces is the spaces of an org caller sees: every one for a member of the org,
// the ones they hold a role in otherwise.
func (o *Orgs) Spaces(ctx context.Context, caller, orgName string) ([]Space, error) {
	if ok, err := o.ready(ctx); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNotFound
	}
	g, err := visible(ctx, o.db, caller, orgName)
	if err != nil {
		return nil, err
	}
	r, err := orgRole(ctx, o.db, g.id, caller)
	if err != nil {
		return nil, err
	}
	rows, err := o.db.Query(ctx, `SELECT s.id, s.name, s.created, COALESCE(m.role, '') FROM spaces s
		LEFT JOIN space_members m ON m.space_id = s.id AND m.user_id = ?
		WHERE s.org_id = ? ORDER BY s.name`, caller, g.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Space
	for rows.Next() {
		var s Space
		var sr string
		if err := rows.Scan(&s.ID, &s.Name, &s.Created, &sr); err != nil {
			return nil, err
		}
		s.Org, s.Role = g.name, max(r, roleOf(sr))
		if s.Role > None {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

// DeleteSpace deletes a space holding no project, which takes an admin of its
// org. An org's last space stays.
func (o *Orgs) DeleteSpace(ctx context.Context, caller, orgName, spaceName string) error {
	return o.write(ctx, func(tx *boost.Tx) error {
		g, err := visible(ctx, tx, caller, orgName)
		if err != nil {
			return err
		}
		s, err := spaceNamed(ctx, tx, g.id, spaceName)
		if err != nil {
			return err
		}
		r, err := orgRole(ctx, tx, g.id, caller)
		if err != nil {
			return err
		}
		if err := atLeast(r, Admin); err != nil {
			return err
		}
		n, err := projectsIn(ctx, tx, `space_id = ?`, s.id)
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrNotEmpty
		}
		var spaces int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM spaces WHERE org_id = ?`, g.id).Scan(&spaces); err != nil {
			return err
		}
		if spaces == 1 {
			return ErrLastSpace
		}
		for _, stmt := range []string{
			`DELETE FROM invitations WHERE space_id = ?`,
			`DELETE FROM space_members WHERE space_id = ?`,
			`DELETE FROM spaces WHERE id = ?`,
		} {
			if _, err := tx.Exec(ctx, stmt, s.id); err != nil {
				return err
			}
		}
		return nil
	})
}

// scope is an org, or one space of it, and the role that applies to the caller
// there.
type scope struct {
	org   org
	space space
	role  Role
}

func (s scope) inSpace() bool { return s.space.id != "" }

func (s scope) table() (table, column, id string) {
	if s.inSpace() {
		return "space_members", "space_id", s.space.id
	}
	return "org_members", "org_id", s.org.id
}

// scopeOf resolves an org, and a space of it when spaceName is set, for caller.
// In a space the caller's role is the one that applies there; in an org, theirs in
// the org.
func scopeOf(ctx context.Context, q query, caller, orgName, spaceName string) (scope, error) {
	g, err := visible(ctx, q, caller, orgName)
	if err != nil {
		return scope{}, err
	}
	sc := scope{org: g}
	if spaceName == "" {
		sc.role, err = orgRole(ctx, q, g.id, caller)
		return sc, err
	}
	if sc.space, err = spaceNamed(ctx, q, g.id, spaceName); err != nil {
		return scope{}, err
	}
	sc.role, err = applies(ctx, q, g.id, sc.space.id, caller)
	if err == nil && sc.role == None {
		return scope{}, ErrNotFound
	}
	return sc, err
}

// Members is an org's members, or a space's, for anyone who sees it.
func (o *Orgs) Members(ctx context.Context, caller, orgName, spaceName string) ([]Member, error) {
	if ok, err := o.ready(ctx); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNotFound
	}
	sc, err := scopeOf(ctx, o.db, caller, orgName, spaceName)
	if err != nil {
		return nil, err
	}
	if sc.role == None {
		return nil, ErrNotFound
	}
	table, column, id := sc.table()
	rows, err := o.db.Query(ctx, `SELECT user_id, `+usernameExpr+`, role, added FROM `+table+` WHERE `+column+` = ? ORDER BY added, user_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		m := Member{Org: sc.org.name, Space: sc.space.name}
		var r string
		if err := rows.Scan(&m.User, &m.Username, &r, &m.Added); err != nil {
			return nil, err
		}
		m.Role = roleOf(r)
		out = append(out, m)
	}
	return out, rows.Err()
}

// manage checks that caller may give role to, or take it from, a member holding
// had: an admin of the scope, and an owner where an owner is involved. A personal
// org has its user alone.
func manage(sc scope, had, role Role) error {
	if sc.org.personal() {
		return ErrPersonal
	}
	if err := atLeast(sc.role, Admin); err != nil {
		return err
	}
	if had == Owner || role == Owner {
		return atLeast(sc.role, Owner)
	}
	return nil
}

// lastOwner reports whether user is the org's only owner.
func lastOwner(ctx context.Context, q query, sc scope, user string, had Role) (bool, error) {
	if sc.inSpace() || had != Owner {
		return false, nil
	}
	var owners int
	err := q.QueryRow(ctx, `SELECT count(*) FROM org_members WHERE org_id = ? AND role = ?`, sc.org.id, Owner.String()).Scan(&owners)
	return owners == 1, err
}

// SetRole changes a member's role in an org or a space.
func (o *Orgs) SetRole(ctx context.Context, caller, orgName, spaceName, username string, role Role) (Member, error) {
	if !validRole(role) {
		return Member{}, fmt.Errorf("%w: a role is viewer, contributor, admin or owner", ErrInvalid)
	}
	var out Member
	err := o.write(ctx, func(tx *boost.Tx) error {
		sc, err := scopeOf(ctx, tx, caller, orgName, spaceName)
		if err != nil {
			return err
		}
		// A personal org's one member, in it and in its spaces, never changes.
		if sc.org.personal() {
			return ErrPersonal
		}
		user, err := userNamed(ctx, tx, username)
		if err != nil {
			return err
		}
		table, column, id := sc.table()
		had, err := roleIn(ctx, tx, table, column, id, user)
		if err != nil {
			return err
		}
		if had == None {
			return fmt.Errorf("%w: %s is no member there", ErrNotFound, username)
		}
		if err := manage(sc, had, role); err != nil {
			return err
		}
		if last, err := lastOwner(ctx, tx, sc, user, had); err != nil {
			return err
		} else if last && role != Owner {
			return ErrLastOwner
		}
		if _, err := tx.Exec(ctx, `UPDATE `+table+` SET role = ? WHERE `+column+` = ? AND user_id = ?`, role.String(), id, user); err != nil {
			return err
		}
		out = Member{Org: sc.org.name, Space: sc.space.name, User: user, Username: strings.ToLower(username), Role: role}
		return tx.QueryRow(ctx, `SELECT added FROM `+table+` WHERE `+column+` = ? AND user_id = ?`, id, user).Scan(&out.Added)
	})
	return out, err
}

// RemoveMember takes a member out of an org, with their roles in its spaces, or
// out of one space.
func (o *Orgs) RemoveMember(ctx context.Context, caller, orgName, spaceName, username string) error {
	return o.write(ctx, func(tx *boost.Tx) error {
		sc, err := scopeOf(ctx, tx, caller, orgName, spaceName)
		if err != nil {
			return err
		}
		// A personal org's one member, in it and in its spaces, never changes.
		if sc.org.personal() {
			return ErrPersonal
		}
		user, err := userNamed(ctx, tx, username)
		if err != nil {
			return err
		}
		table, column, id := sc.table()
		had, err := roleIn(ctx, tx, table, column, id, user)
		if err != nil {
			return err
		}
		if had == None {
			return fmt.Errorf("%w: %s is no member there", ErrNotFound, username)
		}
		if err := manage(sc, had, None); err != nil {
			return err
		}
		if last, err := lastOwner(ctx, tx, sc, user, had); err != nil {
			return err
		} else if last {
			return ErrLastOwner
		}
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE `+column+` = ? AND user_id = ?`, id, user); err != nil {
			return err
		}
		if sc.inSpace() {
			return nil
		}
		_, err = tx.Exec(ctx, `DELETE FROM space_members WHERE user_id = ? AND space_id IN (SELECT id FROM spaces WHERE org_id = ?)`, user, sc.org.id)
		return err
	})
}

// Invite asks a user to join an org, or a space of it, with a role (D85). Asked
// again, the invitation takes the new role. A member of the org is invited to a
// space only to a role above the one they hold there.
func (o *Orgs) Invite(ctx context.Context, caller, orgName, spaceName, username string, role Role) (Invitation, error) {
	if !validRole(role) {
		return Invitation{}, fmt.Errorf("%w: a role is viewer, contributor, admin or owner", ErrInvalid)
	}
	var out Invitation
	err := o.write(ctx, func(tx *boost.Tx) error {
		sc, err := scopeOf(ctx, tx, caller, orgName, spaceName)
		if err != nil {
			return err
		}
		if err := manage(sc, None, role); err != nil {
			return err
		}
		user, err := userNamed(ctx, tx, username)
		if err != nil {
			return err
		}
		// In a space, a role no higher than the one that already applies there would
		// change nothing (D89).
		had, err := orgRole(ctx, tx, sc.org.id, user)
		if err != nil {
			return err
		}
		if sc.inSpace() {
			if had, err = applies(ctx, tx, sc.org.id, sc.space.id, user); err != nil {
				return err
			}
		}
		if had != None && (!sc.inSpace() || had >= role) {
			return ErrMember
		}
		now := o.now()
		out = Invitation{ID: newID(), Org: sc.org.name, Space: sc.space.name, User: user, Username: strings.ToLower(username), Role: role, By: caller, Created: now}
		if _, err := tx.Exec(ctx, `DELETE FROM invitations WHERE org_id = ? AND space_id = ? AND user_id = ?`, sc.org.id, sc.space.id, user); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO invitations (id, org_id, space_id, user_id, role, created, created_by) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			out.ID, sc.org.id, sc.space.id, user, role.String(), now, caller)
		return err
	})
	return out, err
}

const invitationColumns = `i.id, g.name, COALESCE(s.name, ''), i.user_id, ` + `COALESCE((SELECT name FROM orgs WHERE id = '` + PersonalPrefix + `' || i.user_id), '')` + `, i.role, i.created_by, i.created
	FROM invitations i JOIN orgs g ON g.id = i.org_id LEFT JOIN spaces s ON s.id = i.space_id`

func scanInvitations(rows *boost.Rows) ([]Invitation, error) {
	defer rows.Close()
	var out []Invitation
	for rows.Next() {
		var in Invitation
		var r string
		if err := rows.Scan(&in.ID, &in.Org, &in.Space, &in.User, &in.Username, &r, &in.By, &in.Created); err != nil {
			return nil, err
		}
		in.Role = roleOf(r)
		out = append(out, in)
	}
	return out, rows.Err()
}

// Invitations is the caller's own invitations, or, when orgName is set, the org's,
// which takes an admin of it.
func (o *Orgs) Invitations(ctx context.Context, caller, orgName string) ([]Invitation, error) {
	if ok, err := o.ready(ctx); err != nil {
		return nil, err
	} else if !ok {
		if orgName != "" {
			return nil, ErrNotFound
		}
		return nil, nil
	}
	if orgName == "" {
		rows, err := o.db.Query(ctx, `SELECT `+invitationColumns+` WHERE i.user_id = ? ORDER BY i.created, i.id`, caller)
		if err != nil {
			return nil, err
		}
		return scanInvitations(rows)
	}
	sc, err := scopeOf(ctx, o.db, caller, orgName, "")
	if err != nil {
		return nil, err
	}
	if err := atLeast(sc.role, Admin); err != nil {
		return nil, err
	}
	rows, err := o.db.Query(ctx, `SELECT `+invitationColumns+` WHERE i.org_id = ? ORDER BY i.created, i.id`, sc.org.id)
	if err != nil {
		return nil, err
	}
	return scanInvitations(rows)
}

type invitation struct {
	org, space, user, role string
}

func invitationByID(ctx context.Context, q query, id string) (invitation, error) {
	var in invitation
	err := q.QueryRow(ctx, `SELECT org_id, space_id, user_id, role FROM invitations WHERE id = ?`, id).Scan(&in.org, &in.space, &in.user, &in.role)
	if errors.Is(err, sql.ErrNoRows) {
		return invitation{}, ErrNotFound
	}
	return in, err
}

// Accept makes the invitee a member with the role they were invited with.
func (o *Orgs) Accept(ctx context.Context, caller, id string) (Member, error) {
	var out Member
	err := o.write(ctx, func(tx *boost.Tx) error {
		in, err := invitationByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if in.user != caller {
			return ErrNotFound
		}
		table, column, at := "org_members", "org_id", in.org
		if in.space != "" {
			table, column, at = "space_members", "space_id", in.space
		}
		now := o.now()
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE `+column+` = ? AND user_id = ?`, at, caller); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+table+` (`+column+`, user_id, role, added, added_by) VALUES (?, ?, ?, ?, (SELECT created_by FROM invitations WHERE id = ?))`,
			at, caller, in.role, now, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM invitations WHERE id = ?`, id); err != nil {
			return err
		}
		out = Member{User: caller, Role: roleOf(in.role), Added: now}
		if err := tx.QueryRow(ctx, `SELECT name FROM orgs WHERE id = ?`, in.org).Scan(&out.Org); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT name FROM orgs WHERE id = ?), '')`, PersonalID(caller)).Scan(&out.Username); err != nil {
			return err
		}
		if in.space != "" {
			return tx.QueryRow(ctx, `SELECT name FROM spaces WHERE id = ?`, in.space).Scan(&out.Space)
		}
		return nil
	})
	return out, err
}

// Decline drops an invitation: its invitee declining, or an admin of where it
// invites to withdrawing it.
func (o *Orgs) Decline(ctx context.Context, caller, id string) error {
	return o.write(ctx, func(tx *boost.Tx) error {
		in, err := invitationByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if in.user != caller {
			r, err := orgRole(ctx, tx, in.org, caller)
			if err != nil {
				return err
			}
			if in.space != "" {
				if r, err = applies(ctx, tx, in.org, in.space, caller); err != nil {
					return err
				}
			}
			if r < Admin {
				return ErrNotFound
			}
		}
		_, err = tx.Exec(ctx, `DELETE FROM invitations WHERE id = ?`, id)
		return err
	})
}

// CreateProject makes a project in a space, which takes a contributor there, and
// issues its id, a UUID v7 (D69). Its name is unique in its org, not only its
// space: a generated name is spelled with the org's and the project's names alone.
func (o *Orgs) CreateProject(ctx context.Context, caller, orgName, spaceName, projectName string) (Project, error) {
	n, err := name("project", projectName)
	if err != nil {
		return Project{}, err
	}
	if spaceName == "" {
		spaceName = DefaultSpace
	}
	var out Project
	err = o.write(ctx, func(tx *boost.Tx) error {
		sc, err := scopeOf(ctx, tx, caller, orgName, spaceName)
		if err != nil {
			return err
		}
		if err := atLeast(sc.role, Contributor); err != nil {
			return err
		}
		var taken int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM projects p JOIN spaces s ON s.id = p.space_id WHERE s.org_id = ? AND p.name = ?`, sc.org.id, n).Scan(&taken); err != nil {
			return err
		}
		if taken > 0 {
			return ErrTaken
		}
		out = Project{ID: newID(), Org: sc.org.name, Space: sc.space.name, Name: n, CreatedBy: caller, Created: o.now()}
		_, err = tx.Exec(ctx, `INSERT INTO projects (id, space_id, name, created, created_by) VALUES (?, ?, ?, ?, ?)`, out.ID, sc.space.id, n, out.Created, caller)
		return err
	})
	return out, err
}

// projectColumns reads a project with the names of its space and org.
const projectColumns = `p.id, g.name, s.name, p.name, p.created_by, p.created, g.id, s.id
	FROM projects p JOIN spaces s ON s.id = p.space_id JOIN orgs g ON g.id = s.org_id`

// Projects is the projects caller may see, in one org, or one space of it, when
// they are named.
func (o *Orgs) Projects(ctx context.Context, caller, orgName, spaceName string) ([]Project, error) {
	if ok, err := o.ready(ctx); err != nil {
		return nil, err
	} else if !ok {
		if orgName != "" {
			return nil, ErrNotFound
		}
		return nil, nil
	}
	where, args := `1 = 1`, []any{}
	if orgName != "" {
		g, err := visible(ctx, o.db, caller, orgName)
		if err != nil {
			return nil, err
		}
		where, args = `g.id = ?`, append(args, g.id)
		if spaceName != "" {
			s, err := spaceNamed(ctx, o.db, g.id, spaceName)
			if err != nil {
				return nil, err
			}
			where, args = where+` AND s.id = ?`, append(args, s.id)
		}
	}
	rows, err := o.db.Query(ctx, `SELECT `+projectColumns+` WHERE `+where+` AND (
		EXISTS (SELECT 1 FROM org_members m WHERE m.org_id = g.id AND m.user_id = ?) OR
		EXISTS (SELECT 1 FROM space_members m WHERE m.space_id = s.id AND m.user_id = ?))
		ORDER BY g.name, s.name, p.name`, append(args, caller, caller)...)
	if err != nil {
		return nil, err
	}
	return scanProjects(rows)
}

// AllProjects is every project of every org, sorted by id, for the cloud's own
// tools.
func (o *Orgs) AllProjects(ctx context.Context) ([]Project, error) {
	if ok, err := o.ready(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := o.db.Query(ctx, `SELECT `+projectColumns+` ORDER BY p.id`)
	if err != nil {
		return nil, err
	}
	return scanProjects(rows)
}

func scanProjects(rows *boost.Rows) ([]Project, error) {
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var p Project
		var orgID, spaceID string
		if err := rows.Scan(&p.ID, &p.Org, &p.Space, &p.Name, &p.CreatedBy, &p.Created, &orgID, &spaceID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ProjectRef names a project by its id, or by its path when the id is empty.
type ProjectRef struct {
	ID, Org, Space, Name string
}

// Project is one project, for a caller who may see it.
func (o *Orgs) Project(ctx context.Context, caller string, ref ProjectRef) (Project, error) {
	if ok, err := o.ready(ctx); err != nil {
		return Project{}, err
	} else if !ok {
		return Project{}, ErrNotFound
	}
	where, args := `p.id = ?`, []any{ref.ID}
	if ref.ID == "" {
		if ref.Space == "" {
			ref.Space = DefaultSpace
		}
		where, args = `g.name = ? AND s.name = ? AND p.name = ?`, []any{strings.ToLower(ref.Org), strings.ToLower(ref.Space), strings.ToLower(ref.Name)}
	}
	var p Project
	var orgID, spaceID string
	err := o.db.QueryRow(ctx, `SELECT `+projectColumns+` WHERE `+where, args...).Scan(&p.ID, &p.Org, &p.Space, &p.Name, &p.CreatedBy, &p.Created, &orgID, &spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, err
	}
	r, err := applies(ctx, o.db, orgID, spaceID, caller)
	if err != nil {
		return Project{}, err
	}
	if r == None {
		return Project{}, ErrNotFound
	}
	return p, nil
}
