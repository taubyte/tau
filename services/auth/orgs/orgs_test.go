package orgs

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samyfodil/musql/boost"

	"github.com/google/uuid"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/services/auth/txn"
)

// ticking is a clock a second further on at every read, so what is made later
// sorts later.
type ticking struct{ at time.Time }

func (c *ticking) Now() time.Time {
	c.at = c.at.Add(time.Second)
	return c.at
}

// openRawDB is a musql database in Leader mode, which this node writes when
// writes says so, read and written through boost.
func openRawDB(t *testing.T, writes bool) *boost.DB {
	t.Helper()
	db, err := replication.Open(t.Context(), filepath.Join(t.TempDir(), "orgs.db"), replication.Leader(func() bool { return writes }))
	require.NoError(t, err)
	fast, err := replication.Boost(db)
	require.NoError(t, err)
	t.Cleanup(func() {
		fast.Close()
		db.Close()
	})
	return fast
}

// openDB is such a database holding the orgs' tables.
func openDB(t *testing.T, writes bool) *txn.DB {
	t.Helper()
	return txn.New(openRawDB(t, writes), "projects", slices.Concat(Schema, LinkSchema)...)
}

func openOrgs(t *testing.T) *Orgs {
	t.Helper()
	return New(openDB(t, true), &ticking{at: time.Unix(1_800_000_000, 0)}, &memCreds{})
}

// people signs each user up: a personal org named after them.
func people(t *testing.T, o *Orgs, users ...string) {
	t.Helper()
	for _, u := range users {
		_, err := o.createPersonal(t.Context(), u, u+"-name")
		require.NoError(t, err)
	}
}

func names[T any](in []T, of func(T) string) []string {
	out := []string{}
	for _, t := range in {
		out = append(out, of(t))
	}
	return out
}

func TestNothingIsReadBeforeTheFirstWriteMakesTheTables(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)

	gs, err := o.Orgs(ctx, "u1")
	require.NoError(t, err)
	require.Empty(t, gs)
	_, err = o.Spaces(ctx, "u1", "acme")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = o.Members(ctx, "u1", "acme", "")
	require.ErrorIs(t, err, ErrNotFound)
	ins, err := o.Invitations(ctx, "u1", "")
	require.NoError(t, err)
	require.Empty(t, ins)
	_, err = o.Invitations(ctx, "u1", "acme")
	require.ErrorIs(t, err, ErrNotFound)
	ps, err := o.Projects(ctx, "u1", "", "")
	require.NoError(t, err)
	require.Empty(t, ps)
	_, err = o.Projects(ctx, "u1", "acme", "")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = o.Project(ctx, "u1", ProjectRef{ID: "nope"})
	require.ErrorIs(t, err, ErrNotFound)
	every, err := o.AllProjects(ctx)
	require.NoError(t, err)
	require.Empty(t, every)
}

// A personal org is its user's: named after them, with its id saying whose, and it
// holds the name against every org and every other user (D88, D96, D97).
func TestAPersonalOrgClaimsItsUsersName(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)

	g, err := o.createPersonal(ctx, "u1", "Samy")
	require.NoError(t, err)
	require.Equal(t, Org{ID: "user-org-u1", Name: "samy", Personal: true, Role: Owner, Created: g.Created}, g)
	sps, err := o.Spaces(ctx, "u1", "samy")
	require.NoError(t, err)
	require.Equal(t, []string{DefaultSpace}, names(sps, func(s Space) string { return s.Name }))

	_, err = o.createPersonal(ctx, "u2", "samy")
	require.ErrorIs(t, err, ErrTaken, "a second user took a name")
	_, err = o.CreateOrg(ctx, "u2", "SAMY")
	require.ErrorIs(t, err, ErrTaken, "an org took a username")

	for _, bad := range []string{"", "-lead", "has space", "a/b", string(make([]byte, 65))} {
		_, err := o.createPersonal(ctx, "u3", bad)
		require.ErrorIs(t, err, ErrInvalid, "the name %q was taken", bad)
	}
	_, err = o.createPersonal(ctx, "", "nobody")
	require.ErrorIs(t, err, ErrInvalid)

	user, err := userNamed(ctx, o.db, "samy")
	require.NoError(t, err)
	require.Equal(t, "u1", user)
	_, err = o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	_, err = userNamed(ctx, o.db, "acme")
	require.ErrorIs(t, err, ErrNotFound, "an org's name named a user")
}

func TestAnOrgIsMadeWithItsCreatorAsOwnerAndADefaultSpace(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2")

	g, err := o.CreateOrg(ctx, "u1", "Acme")
	require.NoError(t, err)
	require.Equal(t, "acme", g.Name)
	require.False(t, g.Personal)
	require.Equal(t, Owner, g.Role)
	id, err := uuid.Parse(g.ID)
	require.NoError(t, err)
	require.EqualValues(t, 7, id.Version())

	gs, err := o.Orgs(ctx, "u1")
	require.NoError(t, err)
	require.Equal(t, []string{"acme", "u1-name"}, names(gs, func(g Org) string { return g.Name }))
	gs, err = o.Orgs(ctx, "u2")
	require.NoError(t, err)
	require.Equal(t, []string{"u2-name"}, names(gs, func(g Org) string { return g.Name }), "a user sees an org they are not in")

	_, err = o.Spaces(ctx, "u2", "acme")
	require.ErrorIs(t, err, ErrNotFound, "an outsider was told the org exists")
	_, err = o.CreateOrg(ctx, "u2", "acme")
	require.ErrorIs(t, err, ErrTaken)
	_, err = o.CreateOrg(ctx, "u2", "no way")
	require.ErrorIs(t, err, ErrInvalid)
}

func TestAnInvitationIsAcceptedOrDeclinedByItsInvitee(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2", "u3")
	_, err := o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)

	in, err := o.Invite(ctx, "u1", "acme", "", "U2-Name", Contributor)
	require.NoError(t, err)
	require.Equal(t, Invitation{ID: in.ID, Org: "acme", User: "u2", Username: "u2-name", Role: Contributor, By: "u1", Created: in.Created}, in)

	mine, err := o.Invitations(ctx, "u2", "")
	require.NoError(t, err)
	require.Equal(t, []Invitation{in}, mine)
	theirs, err := o.Invitations(ctx, "u1", "acme")
	require.NoError(t, err)
	require.Equal(t, []Invitation{in}, theirs)
	_, err = o.Invitations(ctx, "u2", "acme")
	require.ErrorIs(t, err, ErrNotFound, "an invitee read the org's invitations before joining")

	again, err := o.Invite(ctx, "u1", "acme", "", "u2-name", Viewer)
	require.NoError(t, err)
	mine, err = o.Invitations(ctx, "u2", "")
	require.NoError(t, err)
	require.Equal(t, []Invitation{again}, mine, "inviting again kept two invitations")

	_, err = o.Accept(ctx, "u3", again.ID)
	require.ErrorIs(t, err, ErrNotFound, "someone else accepted an invitation")
	m, err := o.Accept(ctx, "u2", again.ID)
	require.NoError(t, err)
	require.Equal(t, Member{Org: "acme", User: "u2", Username: "u2-name", Role: Viewer, Added: m.Added}, m)
	_, err = o.Accept(ctx, "u2", again.ID)
	require.ErrorIs(t, err, ErrNotFound, "an invitation was accepted twice")

	ms, err := o.Members(ctx, "u2", "acme", "")
	require.NoError(t, err)
	require.Equal(t, []string{"u1-name:owner", "u2-name:viewer"}, names(ms, func(m Member) string { return m.Username + ":" + m.Role.String() }))

	_, err = o.Invite(ctx, "u1", "acme", "", "u2-name", Admin)
	require.ErrorIs(t, err, ErrMember)
	_, err = o.Invite(ctx, "u2", "acme", "", "u3-name", Viewer)
	require.ErrorIs(t, err, ErrForbidden, "a viewer invited someone")
	_, err = o.Invite(ctx, "u1", "u1-name", "", "u3-name", Viewer)
	require.ErrorIs(t, err, ErrPersonal, "someone was invited to a personal org")
	_, err = o.Invite(ctx, "u1", "acme", "", "nobody", Viewer)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = o.Invite(ctx, "u1", "acme", "", "u3-name", None)
	require.ErrorIs(t, err, ErrInvalid)

	// Declined by its invitee, or withdrawn by an admin; nobody else may.
	in3, err := o.Invite(ctx, "u1", "acme", "", "u3-name", Viewer)
	require.NoError(t, err)
	require.ErrorIs(t, o.Decline(ctx, "u2", in3.ID), ErrNotFound)
	require.NoError(t, o.Decline(ctx, "u3", in3.ID))
	in3, err = o.Invite(ctx, "u1", "acme", "", "u3-name", Viewer)
	require.NoError(t, err)
	require.NoError(t, o.Decline(ctx, "u1", in3.ID))
	require.ErrorIs(t, o.Decline(ctx, "u1", in3.ID), ErrNotFound)
}

// A space role raises the org's role in that space and never lowers it (D89), and a
// member of a space alone sees that org and that space only.
func TestTheRoleThatAppliesInASpaceIsTheHigherOfTheTwo(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2", "u3")
	_, err := o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	_, err = o.CreateSpace(ctx, "u1", "acme", "web")
	require.NoError(t, err)

	join := func(user, space string, r Role) {
		in, err := o.Invite(ctx, "u1", "acme", space, user+"-name", r)
		require.NoError(t, err)
		_, err = o.Accept(ctx, user, in.ID)
		require.NoError(t, err)
	}
	join("u2", "", Contributor)
	_, err = o.Invite(ctx, "u1", "acme", "web", "u2-name", Viewer)
	require.ErrorIs(t, err, ErrMember, "a space role below the org's was given")
	join("u2", "web", Admin)
	join("u3", "web", Admin)

	sps, err := o.Spaces(ctx, "u2", "acme")
	require.NoError(t, err)
	require.Equal(t, []string{"default:contributor", "web:admin"}, names(sps, func(s Space) string { return s.Name + ":" + s.Role.String() }))

	gs, err := o.Orgs(ctx, "u3")
	require.NoError(t, err)
	require.Equal(t, []Org{{ID: gs[0].ID, Name: "acme", Role: None, Created: gs[0].Created}, {ID: "user-org-u3", Name: "u3-name", Personal: true, Role: Owner, Created: gs[1].Created}}, gs)
	sps, err = o.Spaces(ctx, "u3", "acme")
	require.NoError(t, err)
	require.Equal(t, []string{"web:admin"}, names(sps, func(s Space) string { return s.Name + ":" + s.Role.String() }))
	_, err = o.Members(ctx, "u3", "acme", "")
	require.ErrorIs(t, err, ErrNotFound, "a member of a space alone read the org's members")
	ms, err := o.Members(ctx, "u3", "acme", "web")
	require.NoError(t, err)
	require.Equal(t, []string{"u2-name:admin", "u3-name:admin"}, names(ms, func(m Member) string { return m.Username + ":" + m.Role.String() }))

	_, err = o.CreateProject(ctx, "u3", "acme", "web", "site")
	require.NoError(t, err, "a space admin could not make a project in their space")
	_, err = o.CreateProject(ctx, "u3", "acme", "", "elsewhere")
	require.ErrorIs(t, err, ErrNotFound, "a member of a space alone reached another space")
	_, err = o.CreateSpace(ctx, "u3", "acme", "more")
	require.ErrorIs(t, err, ErrForbidden, "a space admin made a space")

	in, err := o.Invite(ctx, "u3", "acme", "web", "u1-name", Viewer)
	require.ErrorIs(t, err, ErrMember, "the org's owner was invited to a space they hold a role in through the org: %+v", in)
}

func TestOnlyAnOwnerTouchesAnOwnerAndTheLastOneStays(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2", "u3")
	_, err := o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	for user, r := range map[string]Role{"u2": Admin, "u3": Viewer} {
		in, err := o.Invite(ctx, "u1", "acme", "", user+"-name", r)
		require.NoError(t, err)
		_, err = o.Accept(ctx, user, in.ID)
		require.NoError(t, err)
	}

	_, err = o.SetRole(ctx, "u2", "acme", "", "u3-name", Owner)
	require.ErrorIs(t, err, ErrForbidden, "an admin made an owner")
	_, err = o.SetRole(ctx, "u2", "acme", "", "u1-name", Viewer)
	require.ErrorIs(t, err, ErrForbidden, "an admin demoted an owner")
	_, err = o.Invite(ctx, "u2", "acme", "", "u3-name", Owner)
	require.ErrorIs(t, err, ErrForbidden, "an admin invited an owner")
	m, err := o.SetRole(ctx, "u2", "acme", "", "u3-name", Contributor)
	require.NoError(t, err)
	require.Equal(t, Member{Org: "acme", User: "u3", Username: "u3-name", Role: Contributor, Added: m.Added}, m)

	_, err = o.SetRole(ctx, "u1", "acme", "", "u1-name", Admin)
	require.ErrorIs(t, err, ErrLastOwner)
	require.ErrorIs(t, o.RemoveMember(ctx, "u1", "acme", "", "u1-name"), ErrLastOwner)
	_, err = o.SetRole(ctx, "u1", "acme", "", "u2-name", Owner)
	require.NoError(t, err)
	_, err = o.SetRole(ctx, "u2", "acme", "", "u1-name", Admin)
	require.NoError(t, err, "with a second owner, the first could not step down")

	_, err = o.SetRole(ctx, "u2", "acme", "", "u3-name", None)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = o.SetRole(ctx, "u2", "acme", "", "nobody", Viewer)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = o.SetRole(ctx, "u2", "u2-name", "", "u2-name", Viewer)
	require.ErrorIs(t, err, ErrPersonal)
	_, err = o.SetRole(ctx, "u2", "acme", "default", "u3-name", Viewer)
	require.ErrorIs(t, err, ErrNotFound, "a role was changed in a space the member holds none in")
}

func TestRemovingAMemberFromAnOrgTakesTheirSpaceRolesToo(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2")
	_, err := o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	for space, r := range map[string]Role{"": Contributor, "default": Admin} {
		in, err := o.Invite(ctx, "u1", "acme", space, "u2-name", r)
		require.NoError(t, err)
		_, err = o.Accept(ctx, "u2", in.ID)
		require.NoError(t, err)
	}

	require.ErrorIs(t, o.RemoveMember(ctx, "u2", "acme", "", "u1-name"), ErrForbidden)
	require.NoError(t, o.RemoveMember(ctx, "u1", "acme", "default", "u2-name"))
	require.ErrorIs(t, o.RemoveMember(ctx, "u1", "acme", "default", "u2-name"), ErrNotFound)
	require.ErrorIs(t, o.RemoveMember(ctx, "u1", "acme", "", "nobody"), ErrNotFound)

	in, err := o.Invite(ctx, "u1", "acme", "default", "u2-name", Admin)
	require.NoError(t, err)
	_, err = o.Accept(ctx, "u2", in.ID)
	require.NoError(t, err)
	require.NoError(t, o.RemoveMember(ctx, "u1", "acme", "", "u2-name"))
	gs, err := o.Orgs(ctx, "u2")
	require.NoError(t, err)
	require.Equal(t, []string{"u2-name"}, names(gs, func(g Org) string { return g.Name }), "a member removed from an org kept a space in it")
}

func TestSpacesAreMadeByAdminsAndOnlyEmptyOnesGo(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2")
	_, err := o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	in, err := o.Invite(ctx, "u1", "acme", "", "u2-name", Contributor)
	require.NoError(t, err)
	_, err = o.Accept(ctx, "u2", in.ID)
	require.NoError(t, err)

	_, err = o.CreateSpace(ctx, "u2", "acme", "web")
	require.ErrorIs(t, err, ErrForbidden)
	sp, err := o.CreateSpace(ctx, "u1", "acme", "Web")
	require.NoError(t, err)
	require.Equal(t, Space{ID: sp.ID, Org: "acme", Name: "web", Role: Owner, Created: sp.Created}, sp)
	_, err = o.CreateSpace(ctx, "u1", "acme", "web")
	require.ErrorIs(t, err, ErrTaken)
	_, err = o.CreateSpace(ctx, "u1", "acme", "not ok")
	require.ErrorIs(t, err, ErrInvalid)

	_, err = o.CreateProject(ctx, "u2", "acme", "web", "site")
	require.NoError(t, err)
	require.ErrorIs(t, o.DeleteSpace(ctx, "u2", "acme", "default"), ErrForbidden)
	require.ErrorIs(t, o.DeleteSpace(ctx, "u1", "acme", "web"), ErrNotEmpty)
	require.ErrorIs(t, o.DeleteSpace(ctx, "u1", "acme", "nope"), ErrNotFound)
	require.NoError(t, o.DeleteSpace(ctx, "u1", "acme", "default"))

	_, err = o.CreateSpace(ctx, "u1", "u1-name", "work")
	require.NoError(t, err, "a user could not add a space to their personal org")
	require.NoError(t, o.DeleteSpace(ctx, "u1", "u1-name", "work"))
	require.ErrorIs(t, o.DeleteSpace(ctx, "u1", "u1-name", "default"), ErrLastSpace)
}

func TestAProjectIsIssuedAUUIDAndANameUniqueInItsOrg(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2", "u3")
	_, err := o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	_, err = o.CreateSpace(ctx, "u1", "acme", "web")
	require.NoError(t, err)
	in, err := o.Invite(ctx, "u1", "acme", "", "u2-name", Viewer)
	require.NoError(t, err)
	_, err = o.Accept(ctx, "u2", in.ID)
	require.NoError(t, err)

	p, err := o.CreateProject(ctx, "u1", "acme", "", "Shop")
	require.NoError(t, err)
	require.Equal(t, Project{ID: p.ID, Org: "acme", Space: "default", Name: "shop", CreatedBy: "u1", Created: p.Created}, p)
	id, err := uuid.Parse(p.ID)
	require.NoError(t, err)
	require.EqualValues(t, 7, id.Version())

	_, err = o.CreateProject(ctx, "u1", "acme", "default", "shop")
	require.ErrorIs(t, err, ErrTaken)
	_, err = o.CreateProject(ctx, "u1", "acme", "web", "shop")
	require.ErrorIs(t, err, ErrTaken, "one name was used in two spaces of an org, which a generated name could not tell apart")
	other, err := o.CreateProject(ctx, "u1", "acme", "web", "store")
	require.NoError(t, err)
	_, err = o.CreateProject(ctx, "u1", "acme", "web", "shop_front")
	require.ErrorIs(t, err, ErrInvalid, "a name that is no DNS label")
	_, err = o.CreateProject(ctx, "u2", "acme", "web", "mine")
	require.ErrorIs(t, err, ErrForbidden, "a viewer made a project")
	_, err = o.CreateProject(ctx, "u1", "acme", "web", "bad name")
	require.ErrorIs(t, err, ErrInvalid)
	mine, err := o.CreateProject(ctx, "u3", "u3-name", "", "notes")
	require.NoError(t, err)

	all, err := o.Projects(ctx, "u2", "", "")
	require.NoError(t, err)
	require.Equal(t, []string{"acme/default/shop", "acme/web/store"}, names(all, func(p Project) string { return p.Org + "/" + p.Space + "/" + p.Name }))
	inWeb, err := o.Projects(ctx, "u2", "acme", "web")
	require.NoError(t, err)
	require.Equal(t, []Project{other}, inWeb)
	_, err = o.Projects(ctx, "u2", "acme", "nope")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = o.Projects(ctx, "u2", "u3-name", "")
	require.ErrorIs(t, err, ErrNotFound)

	byID, err := o.Project(ctx, "u2", ProjectRef{ID: p.ID})
	require.NoError(t, err)
	require.Equal(t, p, byID)
	byPath, err := o.Project(ctx, "u2", ProjectRef{Org: "ACME", Name: "shop"})
	require.NoError(t, err)
	require.Equal(t, p, byPath, "a path without a space did not mean the default space")
	_, err = o.Project(ctx, "u2", ProjectRef{ID: mine.ID})
	require.ErrorIs(t, err, ErrNotFound, "someone read a project of another's personal org")

	every, err := o.AllProjects(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []Project{p, other, mine}, every, "the operator's listing is every org's projects, whoever may see them")
	require.True(t, slices.IsSortedFunc(every, func(a, b Project) int { return strings.Compare(a.ID, b.ID) }), "and in the order of their ids")
}

func TestAnOrgIsDeletedByItsOwnerOnceItHoldsNoProject(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2")
	_, err := o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	in, err := o.Invite(ctx, "u1", "acme", "", "u2-name", Admin)
	require.NoError(t, err)
	_, err = o.Accept(ctx, "u2", in.ID)
	require.NoError(t, err)
	p, err := o.CreateProject(ctx, "u1", "acme", "", "shop")
	require.NoError(t, err)

	require.ErrorIs(t, o.DeleteOrg(ctx, "u2", "acme"), ErrForbidden)
	require.ErrorIs(t, o.DeleteOrg(ctx, "u1", "u1-name"), ErrPersonal)
	require.ErrorIs(t, o.DeleteOrg(ctx, "u1", "acme"), ErrNotEmpty)
	require.ErrorIs(t, o.DeleteOrg(ctx, "u1", "nope"), ErrNotFound)

	_, err = o.db.Exec(ctx, `DELETE FROM projects WHERE id = ?`, p.ID)
	require.NoError(t, err)
	_, err = o.Invite(ctx, "u1", "acme", "default", "u2-name", Admin)
	require.ErrorIs(t, err, ErrMember)
	require.NoError(t, o.DeleteOrg(ctx, "u1", "acme"))
	_, err = o.CreateOrg(ctx, "u2", "acme")
	require.NoError(t, err, "a deleted org's name was not free again")
}

// A database that cannot be read fails every call with its error, and none of
// them panics or answers as though it held nothing.
func TestEveryCallFailsWithTheDatabase(t *testing.T) {
	ctx := t.Context()
	raw := openRawDB(t, true)
	db := txn.New(raw, "projects", slices.Concat(Schema, LinkSchema)...)
	o := New(db, &ticking{}, &memCreds{})
	people(t, o, "u1")
	_, err := o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	_, err = o.createPersonal(ctx, "u2", "bob")
	require.Error(t, err)
	_, err = o.CreateOrg(ctx, "u1", "other")
	require.Error(t, err)
	_, err = o.Orgs(ctx, "u1")
	require.Error(t, err)
	require.Error(t, o.DeleteOrg(ctx, "u1", "acme"))
	_, err = o.CreateSpace(ctx, "u1", "acme", "web")
	require.Error(t, err)
	_, err = o.Spaces(ctx, "u1", "acme")
	require.Error(t, err)
	require.Error(t, o.DeleteSpace(ctx, "u1", "acme", "default"))
	_, err = o.Members(ctx, "u1", "acme", "")
	require.Error(t, err)
	_, err = o.SetRole(ctx, "u1", "acme", "", "u1-name", Admin)
	require.Error(t, err)
	require.Error(t, o.RemoveMember(ctx, "u1", "acme", "", "u1-name"))
	_, err = o.Invite(ctx, "u1", "acme", "", "u1-name", Viewer)
	require.Error(t, err)
	_, err = o.Invitations(ctx, "u1", "")
	require.Error(t, err)
	_, err = o.Invitations(ctx, "u1", "acme")
	require.Error(t, err)
	_, err = o.Accept(ctx, "u1", "x")
	require.Error(t, err)
	require.Error(t, o.Decline(ctx, "u1", "x"))
	_, err = o.CreateProject(ctx, "u1", "acme", "", "shop")
	require.Error(t, err)
	_, err = o.Projects(ctx, "u1", "", "")
	require.Error(t, err)
	_, err = o.Project(ctx, "u1", ProjectRef{ID: "x"})
	require.Error(t, err)
	_, err = o.AllProjects(ctx)
	require.Error(t, err)

	other := openRawDB(t, true)
	before := txn.New(other, "projects", Schema...)
	require.NoError(t, other.Close())
	fresh := New(before, &ticking{}, &memCreds{})
	_, err = fresh.Orgs(ctx, "u1")
	require.Error(t, err, "a database that cannot say whether it has tables answered nothing")
	_, err = fresh.CreateOrg(ctx, "u1", "acme")
	require.Error(t, err)
	for _, read := range []func() error{
		func() error { _, err := fresh.Spaces(ctx, "u1", "acme"); return err },
		func() error { _, err := fresh.Members(ctx, "u1", "acme", ""); return err },
		func() error { _, err := fresh.Invitations(ctx, "u1", ""); return err },
		func() error { _, err := fresh.Projects(ctx, "u1", "", ""); return err },
		func() error { _, err := fresh.Project(ctx, "u1", ProjectRef{ID: "x"}); return err },
		func() error { _, err := fresh.AllProjects(ctx); return err },
	} {
		require.Error(t, read())
		require.NotErrorIs(t, read(), ErrNotFound)
	}
}

// A user removed from the orgs leaves every org and space, and their personal org
// goes; but not while an org has them alone as owner, or their personal org holds
// a project.
func TestRemovingAUserLeavesNoTraceUnlessTheyHoldSomething(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2")
	remove := func(user string) error {
		return o.db.Write(ctx, func(tx *boost.Tx) error { return o.RemoveUser(ctx, tx, user) })
	}
	_, err := o.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	require.ErrorIs(t, remove("u1"), ErrLastOwner)

	in, err := o.Invite(ctx, "u1", "acme", "", "u2-name", Owner)
	require.NoError(t, err)
	_, err = o.Accept(ctx, "u2", in.ID)
	require.NoError(t, err)
	p, err := o.CreateProject(ctx, "u1", "u1-name", "", "notes")
	require.NoError(t, err)
	require.ErrorIs(t, remove("u1"), ErrNotEmpty)

	_, err = o.db.Exec(ctx, `DELETE FROM projects WHERE id = ?`, p.ID)
	require.NoError(t, err)
	require.NoError(t, remove("u1"))
	gs, err := o.Orgs(ctx, "u1")
	require.NoError(t, err)
	require.Empty(t, gs, "a removed user is still in an org")
	ms, err := o.Members(ctx, "u2", "acme", "")
	require.NoError(t, err)
	require.Equal(t, []string{"u2-name"}, names(ms, func(m Member) string { return m.Username }))
	_, err = o.createPersonal(ctx, "u3", "u1-name")
	require.NoError(t, err, "a removed user's name was not free again")
}

// createPersonal makes user's personal org as making their account does.
func (o *Orgs) createPersonal(ctx context.Context, user, username string) (Org, error) {
	if err := o.write(ctx, func(tx *boost.Tx) error { return o.InsertPersonal(ctx, tx, user, username) }); err != nil {
		return Org{}, err
	}
	return o.orgFor(ctx, user, strings.ToLower(username))
}

// A personal org is limited to its user, its owner, and that never changes: they
// are not removed, their role is not changed, in the org or in its spaces, and
// nobody joins it.
func TestAPersonalOrgKeepsItsUserAsItsOnlyOwner(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2")

	require.ErrorIs(t, o.RemoveMember(ctx, "u1", "u1-name", "", "u1-name"), ErrPersonal)
	_, err := o.SetRole(ctx, "u1", "u1-name", "", "u1-name", Admin)
	require.ErrorIs(t, err, ErrPersonal)
	_, err = o.SetRole(ctx, "u1", "u1-name", DefaultSpace, "u1-name", Viewer)
	require.ErrorIs(t, err, ErrPersonal)
	_, err = o.Invite(ctx, "u1", "u1-name", DefaultSpace, "u2-name", Viewer)
	require.ErrorIs(t, err, ErrPersonal)

	ms, err := o.Members(ctx, "u1", "u1-name", "")
	require.NoError(t, err)
	require.Equal(t, []string{"u1-name:owner"}, names(ms, func(m Member) string { return m.Username + ":" + m.Role.String() }))
}
