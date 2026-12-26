package orgs

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/samyfodil/musql/boost"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/services/auth/txn"
)

// memCreds keeps links' credentials in memory, the hook secret and the deploy key
// each under its own key, failing every call with fail when it is set.
type memCreds struct {
	records map[string][]byte
	fail    error
}

const (
	hookPart   = "hook-secret"
	deployPart = "deploy-key"
)

func credsKey(project, repository, part string) string {
	return project + " " + repository + " " + part
}

func (m *memCreds) Keep(_ context.Context, project, repository string, hookSecret []byte, deployKey string, _ int64) error {
	if m.fail != nil {
		return m.fail
	}
	if m.records == nil {
		m.records = map[string][]byte{}
	}
	m.records[credsKey(project, repository, hookPart)] = hookSecret
	m.records[credsKey(project, repository, deployPart)] = []byte(deployKey)
	return nil
}

func (m *memCreds) Drop(_ context.Context, project, repository string) error {
	if m.fail != nil {
		return m.fail
	}
	delete(m.records, credsKey(project, repository, hookPart))
	delete(m.records, credsKey(project, repository, deployPart))
	return nil
}

func (m *memCreds) read(project, repository, part string) ([]byte, error) {
	if m.fail != nil {
		return nil, m.fail
	}
	v, ok := m.records[credsKey(project, repository, part)]
	if !ok {
		return nil, ErrNoCredentials
	}
	return v, nil
}

func (m *memCreds) HookSecret(_ context.Context, project, repository string) (*authv1.LinkHookSecret, error) {
	v, err := m.read(project, repository, hookPart)
	if err != nil {
		return nil, err
	}
	return &authv1.LinkHookSecret{Secret: v}, nil
}

func (m *memCreds) DeployKey(_ context.Context, project, repository string) (*authv1.LinkDeployKey, error) {
	v, err := m.read(project, repository, deployPart)
	if err != nil {
		return nil, err
	}
	return &authv1.LinkDeployKey{Key: string(v)}, nil
}

func (m *memCreds) keys() []string { return slices.Sorted(maps.Keys(m.records)) }

// credentials is the keys a link's credentials are kept under.
func credentials(project, repository string) []string {
	return []string{credsKey(project, repository, deployPart), credsKey(project, repository, hookPart)}
}

// member makes user a member of acme, or of one of its spaces, with role.
func member(t *testing.T, o *Orgs, user, space string, role Role) {
	t.Helper()
	in, err := o.Invite(t.Context(), "u1", "acme", space, user+"-name", role)
	require.NoError(t, err)
	_, err = o.Accept(t.Context(), user, in.ID)
	require.NoError(t, err)
}

// acmeShop is the org acme, owned by u1, with the project shop in its default
// space.
func acmeShop(t *testing.T) (*Orgs, *memCreds, Project) {
	t.Helper()
	return acmeShopOn(t, openRawDB(t, true))
}

// acmeShopOn is acmeShop over raw, which a test closes to fail the store.
func acmeShopOn(t *testing.T, raw *boost.DB) (*Orgs, *memCreds, Project) {
	t.Helper()
	db := txn.New(raw, "projects", slices.Concat(Schema, LinkSchema)...)
	v := &memCreds{}
	o := New(db, &ticking{at: time.Unix(1_800_000_000, 0)}, v)
	people(t, o, "u1", "u2", "u3", "u4")
	_, err := o.CreateOrg(t.Context(), "u1", "acme")
	require.NoError(t, err)
	p, err := o.CreateProject(t.Context(), "u1", "acme", "", "shop")
	require.NoError(t, err)
	return o, v, p
}

const (
	shopRepo = "github.com/acme/shop"
	codeRepo = "github.com/acme/shop-code"
)

// The first repository linked is the project's main one; each link keeps its
// credentials under the repository's own names in the project's link scope, and is
// pending until forge proves it.
func TestTheFirstLinkIsTheMainRepositoryAndEachKeepsItsOwnCredentials(t *testing.T) {
	ctx := t.Context()
	o, v, p := acmeShop(t)

	l, err := o.LinkRepository(ctx, "u1", p.ID, "GitHub.com/Acme/Shop/", []byte("hook"), "deploy")
	require.NoError(t, err)
	require.Equal(t, Link{Project: p.ID, Repository: shopRepo, Host: "github.com", Main: true, LinkedBy: "u1", Linked: l.Linked}, l)
	require.NotZero(t, l.Linked)
	require.Zero(t, l.Proven, "a link is pending until forge proves it")

	code, err := o.LinkRepository(ctx, "u1", p.ID, codeRepo, []byte("hook2"), "deploy")
	require.NoError(t, err)
	require.False(t, code.Main)

	require.Equal(t, []byte("hook"), v.records[credsKey(p.ID, shopRepo, hookPart)])
	require.Equal(t, []byte("deploy"), v.records[credsKey(p.ID, shopRepo, deployPart)])
	require.Equal(t, []byte("hook2"), v.records[credsKey(p.ID, codeRepo, hookPart)])
	require.Equal(t, []byte("deploy"), v.records[credsKey(p.ID, codeRepo, deployPart)])

	ls, err := o.Links(ctx, "u1", p.ID)
	require.NoError(t, err)
	require.Equal(t, []string{shopRepo, codeRepo}, names(ls, func(l Link) string { return l.Repository }))
	require.True(t, ls[0].Main)
}

// One repository may belong to several projects, each with its own credentials.
func TestARepositoryLinkedToTwoProjectsKeepsTwoSetsOfCredentials(t *testing.T) {
	ctx := t.Context()
	o, v, p := acmeShop(t)
	other, err := o.CreateProject(ctx, "u1", "acme", "", "admin")
	require.NoError(t, err)

	_, err = o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("a"), "ka")
	require.NoError(t, err)
	l, err := o.LinkRepository(ctx, "u1", other.ID, shopRepo, []byte("b"), "kb")
	require.NoError(t, err)
	require.True(t, l.Main, "each project has its own main repository")
	require.Equal(t, slices.Sorted(slices.Values(append(credentials(p.ID, shopRepo), credentials(other.ID, shopRepo)...))), v.keys())

	require.NoError(t, o.UnlinkRepository(ctx, "u1", other.ID, shopRepo))
	require.Equal(t, credentials(p.ID, shopRepo), v.keys(), "unlinking from one project left the other's credentials alone")
}

// A relink is refused until it is decided what it does, and nothing is kept for it.
func TestARepositoryIsLinkedToAProjectOnce(t *testing.T) {
	ctx := t.Context()
	o, v, p := acmeShop(t)
	_, err := o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "deploy")
	require.NoError(t, err)

	_, err = o.LinkRepository(ctx, "u1", p.ID, "github.com/ACME/shop", []byte("other"), "other")
	require.ErrorIs(t, err, ErrLinked)
	require.Equal(t, []byte("hook"), v.records[credsKey(p.ID, shopRepo, hookPart)])
	require.Equal(t, []byte("deploy"), v.records[credsKey(p.ID, shopRepo, deployPart)])
}

// Linking and unlinking take admin in the project's space; a member below sees the
// links, and someone outside does not learn the project exists. Nothing is kept for
// a caller refused.
func TestLinkingTakesAdminInTheProjectsSpace(t *testing.T) {
	ctx := t.Context()
	o, v, p := acmeShop(t)
	member(t, o, "u2", "", Contributor)
	member(t, o, "u3", "default", Admin)

	_, err := o.LinkRepository(ctx, "u2", p.ID, shopRepo, []byte("hook"), "deploy")
	require.ErrorIs(t, err, ErrForbidden)
	_, err = o.LinkRepository(ctx, "u4", p.ID, shopRepo, []byte("hook"), "deploy")
	require.ErrorIs(t, err, ErrNotFound)
	require.Empty(t, v.keys())

	_, err = o.LinkRepository(ctx, "u3", p.ID, shopRepo, []byte("hook"), "deploy")
	require.NoError(t, err, "an admin of the space links, with no role in the org")

	ls, err := o.Links(ctx, "u2", p.ID)
	require.NoError(t, err)
	require.Len(t, ls, 1)
	_, err = o.Links(ctx, "u4", p.ID)
	require.ErrorIs(t, err, ErrNotFound)

	require.ErrorIs(t, o.UnlinkRepository(ctx, "u2", p.ID, shopRepo), ErrForbidden)
	require.ErrorIs(t, o.UnlinkRepository(ctx, "u4", p.ID, shopRepo), ErrNotFound)
	require.Equal(t, credentials(p.ID, shopRepo), v.keys(), "a refused unlink removed no credential")
	require.NoError(t, o.UnlinkRepository(ctx, "u3", p.ID, shopRepo))
	require.Empty(t, v.keys())
}

// The main repository is unlinked after every other; unlinking removes the
// repository's credentials.
func TestTheMainRepositoryIsUnlinkedLast(t *testing.T) {
	ctx := t.Context()
	o, v, p := acmeShop(t)
	_, err := o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "deploy")
	require.NoError(t, err)
	_, err = o.LinkRepository(ctx, "u1", p.ID, codeRepo, []byte("hook"), "deploy")
	require.NoError(t, err)

	require.ErrorIs(t, o.UnlinkRepository(ctx, "u1", p.ID, shopRepo), ErrMainLinked)
	require.Equal(t, slices.Sorted(slices.Values(append(credentials(p.ID, shopRepo), credentials(p.ID, codeRepo)...))), v.keys(), "a refused unlink removed no credential")

	require.NoError(t, o.UnlinkRepository(ctx, "u1", p.ID, codeRepo))
	require.Equal(t, credentials(p.ID, shopRepo), v.keys())
	require.ErrorIs(t, o.UnlinkRepository(ctx, "u1", p.ID, codeRepo), ErrNotFound)

	require.NoError(t, o.UnlinkRepository(ctx, "u1", p.ID, shopRepo))
	require.Empty(t, v.keys())
	ls, err := o.Links(ctx, "u1", p.ID)
	require.NoError(t, err)
	require.Empty(t, ls)

	l, err := o.LinkRepository(ctx, "u1", p.ID, codeRepo, []byte("hook"), "deploy")
	require.NoError(t, err)
	require.True(t, l.Main, "with every link gone, the next is the main one")
}

// A link left without its credentials, by an unlink the credentials' store took
// and the database did not, is unlinked by unlinking it again.
func TestUnlinkingAgainFinishesAnUnlinkTheCredentialsStoreTook(t *testing.T) {
	ctx := t.Context()
	o, v, p := acmeShop(t)
	_, err := o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "deploy")
	require.NoError(t, err)
	clear(v.records)

	require.NoError(t, o.UnlinkRepository(ctx, "u1", p.ID, shopRepo))
	ls, err := o.Links(ctx, "u1", p.ID)
	require.NoError(t, err)
	require.Empty(t, ls)
}

func TestALinkNamesARepositoryAndCarriesItsHookSecret(t *testing.T) {
	ctx := t.Context()
	o, v, p := acmeShop(t)
	for _, key := range []string{"", "github.com", "https://github.com/acme/shop", "github.com/acme/../shop", "github.com//shop"} {
		_, err := o.LinkRepository(ctx, "u1", p.ID, key, []byte("hook"), "deploy")
		require.ErrorIs(t, err, ErrInvalid, key)
		require.ErrorIs(t, o.UnlinkRepository(ctx, "u1", p.ID, key), ErrInvalid, key)
	}
	_, err := o.LinkRepository(ctx, "u1", p.ID, shopRepo, nil, "deploy")
	require.ErrorIs(t, err, ErrInvalid)
	_, err = o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "")
	require.ErrorIs(t, err, ErrInvalid, "a link carries its deploy key")
	_, err = o.LinkRepository(ctx, "u1", "no-such-project", shopRepo, []byte("hook"), "deploy")
	require.ErrorIs(t, err, ErrNotFound)
	require.Empty(t, v.keys())
}

// A credentials' store that refuses a write leaves no link behind; one that refuses
// a delete leaves the link, to be unlinked again.
func TestACredentialsStoreThatFailsLeavesTheLinksAsTheyWere(t *testing.T) {
	ctx := t.Context()
	o, v, p := acmeShop(t)
	down := errors.New("store down")

	v.fail = down
	_, err := o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "deploy")
	require.ErrorIs(t, err, down)
	ls, err := o.Links(ctx, "u1", p.ID)
	require.NoError(t, err)
	require.Empty(t, ls)

	v.fail = nil
	_, err = o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "deploy")
	require.NoError(t, err)
	v.fail = down
	_, err = o.LinkRepository(ctx, "u1", p.ID, codeRepo, []byte("hook"), "deploy")
	require.ErrorIs(t, err, down)
	require.ErrorIs(t, o.UnlinkRepository(ctx, "u1", p.ID, shopRepo), down)
	ls, err = o.Links(ctx, "u1", p.ID)
	require.NoError(t, err)
	require.Len(t, ls, 1)
}

func TestNoLinkIsReadOrWrittenBeforeTheTablesAreMade(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	_, err := o.LinkRepository(ctx, "u1", "p", shopRepo, []byte("hook"), "deploy")
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, o.UnlinkRepository(ctx, "u1", "p", shopRepo), ErrNotFound)
	_, err = o.Links(ctx, "u1", "p")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestEveryLinkCallFailsWithTheDatabase(t *testing.T) {
	ctx := t.Context()
	raw := openRawDB(t, true)
	o, _, p := acmeShopOn(t, raw)
	_, err := o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "deploy")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	_, err = o.LinkRepository(ctx, "u1", p.ID, codeRepo, []byte("hook"), "deploy")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFound)
	require.Error(t, o.UnlinkRepository(ctx, "u1", p.ID, shopRepo))
	_, err = o.Links(ctx, "u1", p.ID)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFound)
}

// Every link call over the wire, with the codes a client reads.
func TestLinksOverTheWire(t *testing.T) {
	ctx := t.Context()
	o, v, p := acmeShop(t)
	member(t, o, "u2", "", Viewer)
	c := serveHTTP(t, NewServer(o, bearer{}, raftsql.Leading{}))

	l, err := c.LinkRepository(ctx, as("u1", &authv1.LinkRepositoryRequest{Project: p.ID, Repository: shopRepo, HookSecret: []byte("hook"), DeployKey: "deploy"}))
	require.NoError(t, err)
	require.True(t, l.Msg.GetMain())
	require.Equal(t, "github.com", l.Msg.GetHost())
	require.Zero(t, l.Msg.GetProvenUnix())
	_, err = c.LinkRepository(ctx, as("u1", &authv1.LinkRepositoryRequest{Project: p.ID, Repository: codeRepo, HookSecret: []byte("hook"), DeployKey: "deploy"}))
	require.NoError(t, err)

	_, err = c.LinkRepository(ctx, as("u1", &authv1.LinkRepositoryRequest{Project: p.ID, Repository: shopRepo, HookSecret: []byte("hook"), DeployKey: "deploy"}))
	require.Equal(t, connect.CodeAlreadyExists, code(err))
	_, err = c.LinkRepository(ctx, as("u2", &authv1.LinkRepositoryRequest{Project: p.ID, Repository: "github.com/acme/x", HookSecret: []byte("hook"), DeployKey: "deploy"}))
	require.Equal(t, connect.CodePermissionDenied, code(err))
	_, err = c.LinkRepository(ctx, as("u1", &authv1.LinkRepositoryRequest{Project: p.ID, Repository: "nope"}))
	require.Equal(t, connect.CodeInvalidArgument, code(err))

	ls, err := c.ListLinks(ctx, as("u2", &authv1.ListLinksRequest{Project: p.ID}))
	require.NoError(t, err)
	require.Len(t, ls.Msg.GetLinks(), 2)
	_, err = c.ListLinks(ctx, as("u3", &authv1.ListLinksRequest{Project: p.ID}))
	require.Equal(t, connect.CodeNotFound, code(err))

	_, err = c.UnlinkRepository(ctx, as("u1", &authv1.UnlinkRepositoryRequest{Project: p.ID, Repository: shopRepo}))
	require.Equal(t, connect.CodeFailedPrecondition, code(err))
	_, err = c.UnlinkRepository(ctx, as("u1", &authv1.UnlinkRepositoryRequest{Project: p.ID, Repository: codeRepo}))
	require.NoError(t, err)
	_, err = c.UnlinkRepository(ctx, as("u1", &authv1.UnlinkRepositoryRequest{Project: p.ID, Repository: shopRepo}))
	require.NoError(t, err)
	require.Empty(t, v.keys())
}

// The cloud's own services read links by project, by repository, or all of them,
// with no caller to answer to.
func TestTheCloudsServicesReadLinksByProjectOrRepository(t *testing.T) {
	ctx := t.Context()
	raw := openRawDB(t, true)
	o, v, p := acmeShopOn(t, raw)
	other, err := o.CreateProject(ctx, "u1", "acme", "", "admin")
	require.NoError(t, err)

	none, err := openOrgs(t).LinksOf(ctx, "", "")
	require.NoError(t, err)
	require.Empty(t, none, "before the tables are made there is nothing")

	_, err = o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("a"), "deploy")
	require.NoError(t, err)
	_, err = o.LinkRepository(ctx, "u1", p.ID, codeRepo, []byte("a"), "deploy")
	require.NoError(t, err)
	_, err = o.LinkRepository(ctx, "u1", other.ID, shopRepo, []byte("b"), "kb")
	require.NoError(t, err)

	repos := func(ls []Link) []string {
		return names(ls, func(l Link) string { return l.Project + " " + l.Repository })
	}
	ls, err := o.LinksOf(ctx, p.ID, "")
	require.NoError(t, err)
	require.Equal(t, []string{p.ID + " " + shopRepo, p.ID + " " + codeRepo}, repos(ls))
	ls, err = o.LinksOf(ctx, "", "GitHub.com/Acme/Shop")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{p.ID + " " + shopRepo, other.ID + " " + shopRepo}, repos(ls))
	ls, err = o.LinksOf(ctx, other.ID, shopRepo)
	require.NoError(t, err)
	require.Len(t, ls, 1)
	ls, err = o.LinksOf(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, ls, 3)
	_, err = o.LinksOf(ctx, "", "nope")
	require.ErrorIs(t, err, ErrInvalid)

	mux := http.NewServeMux()
	NewServer(o, bearer{}, raftsql.Leading{}).MountLinks(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := authv1connect.NewLinkServiceClient(srv.Client(), srv.URL, codec.Option())
	got, err := c.Links(ctx, connect.NewRequest(&authv1.LinksRequest{Repository: shopRepo}))
	require.NoError(t, err)
	require.Len(t, got.Msg.GetLinks(), 2)
	_, err = c.Links(ctx, connect.NewRequest(&authv1.LinksRequest{Repository: "nope"}))
	require.Equal(t, connect.CodeInvalidArgument, code(err))

	spelled := connect.NewRequest(&authv1.CredentialsRequest{Project: other.ID, Repository: "GitHub.com/Acme/Shop"})
	hook, err := c.HookSecret(ctx, spelled)
	require.NoError(t, err)
	require.Equal(t, []byte("b"), hook.Msg.GetSecret(), "a link's hook secret is read however its repository is spelled")
	key, err := c.DeployKey(ctx, spelled)
	require.NoError(t, err)
	require.Equal(t, "kb", key.Msg.GetKey(), "a link's deploy key is read however its repository is spelled")
	unkept := connect.NewRequest(&authv1.CredentialsRequest{Project: other.ID, Repository: codeRepo})
	_, err = c.HookSecret(ctx, unkept)
	require.Equal(t, connect.CodeNotFound, code(err))
	_, err = c.DeployKey(ctx, unkept)
	require.Equal(t, connect.CodeNotFound, code(err))
	junk := connect.NewRequest(&authv1.CredentialsRequest{Project: p.ID, Repository: "nope"})
	_, err = c.HookSecret(ctx, junk)
	require.Equal(t, connect.CodeInvalidArgument, code(err))
	_, err = c.DeployKey(ctx, junk)
	require.Equal(t, connect.CodeInvalidArgument, code(err))
	v.fail = errors.New("store down")
	kept := connect.NewRequest(&authv1.CredentialsRequest{Project: p.ID, Repository: shopRepo})
	_, err = c.HookSecret(ctx, kept)
	require.Error(t, err)
	require.NotEqual(t, connect.CodeNotFound, code(err), "a store that cannot answer said nothing is kept")
	_, err = c.DeployKey(ctx, kept)
	require.Error(t, err)
	require.NotEqual(t, connect.CodeNotFound, code(err), "a store that cannot answer said nothing is kept")
	v.fail = nil

	proven, err := c.Prove(ctx, connect.NewRequest(&authv1.ProveLinkRequest{Project: p.ID, Repository: "GitHub.com/Acme/Shop"}))
	require.NoError(t, err)
	require.NotZero(t, proven.Msg.GetProvenUnix())
	_, err = c.Prove(ctx, connect.NewRequest(&authv1.ProveLinkRequest{Project: other.ID, Repository: codeRepo}))
	require.Equal(t, connect.CodeNotFound, code(err))
	_, err = c.Prove(ctx, connect.NewRequest(&authv1.ProveLinkRequest{Project: p.ID, Repository: "nope"}))
	require.Equal(t, connect.CodeInvalidArgument, code(err))

	read, err := c.KeyRead(ctx, connect.NewRequest(&authv1.KeyReadRequest{Project: p.ID, Repository: "GitHub.com/Acme/Shop", Refused: true}))
	require.NoError(t, err)
	require.NotZero(t, read.Msg.GetKeyRefusedUnix())
	read, err = c.KeyRead(ctx, connect.NewRequest(&authv1.KeyReadRequest{Project: p.ID, Repository: shopRepo}))
	require.NoError(t, err)
	require.Zero(t, read.Msg.GetKeyRefusedUnix())
	_, err = c.KeyRead(ctx, connect.NewRequest(&authv1.KeyReadRequest{Project: other.ID, Repository: codeRepo, Refused: true}))
	require.Equal(t, connect.CodeNotFound, code(err))
	_, err = c.KeyRead(ctx, connect.NewRequest(&authv1.KeyReadRequest{Project: p.ID, Repository: "nope"}))
	require.Equal(t, connect.CodeInvalidArgument, code(err))

	role, err := c.Role(ctx, connect.NewRequest(&authv1.LinkRoleRequest{Project: p.ID, User: "u1"}))
	require.NoError(t, err)
	require.Equal(t, authv1.OrgRole(Owner), role.Msg.GetRole())
	_, err = c.Role(ctx, connect.NewRequest(&authv1.LinkRoleRequest{Project: p.ID, User: "u3"}))
	require.Equal(t, connect.CodeNotFound, code(err), "no role is no project")

	named, err := c.Named(ctx, connect.NewRequest(&authv1.NamedRequest{Project: other.ID}))
	require.NoError(t, err)
	require.Equal(t, [2]string{"acme", "admin"}, [2]string{named.Msg.GetOrg(), named.Msg.GetProject()})
	_, err = c.Named(ctx, connect.NewRequest(&authv1.NamedRequest{Project: "no-such-project"}))
	require.Equal(t, connect.CodeNotFound, code(err))
	_, _, err = openOrgs(t).NamesOf(ctx, p.ID)
	require.ErrorIs(t, err, ErrNotFound, "before the tables are made no project is named")

	every, err := c.Projects(ctx, connect.NewRequest(&authv1.AllProjectsRequest{}))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"acme/shop", "acme/admin"}, names(every.Msg.GetProjects(), func(w *authv1.OrgProject) string { return w.GetOrg() + "/" + w.GetName() }))

	require.NoError(t, raw.Close())
	_, err = o.LinksOf(ctx, p.ID, "")
	require.Error(t, err)
	_, err = c.Projects(ctx, connect.NewRequest(&authv1.AllProjectsRequest{}))
	require.Error(t, err)
	_, err = c.Named(ctx, connect.NewRequest(&authv1.NamedRequest{Project: p.ID}))
	require.Error(t, err)
	require.NotEqual(t, connect.CodeNotFound, code(err), "a database that cannot answer said no project is named")
}

// A user's role on a project is the one its space gives them, for the cloud's own
// services: none is no project.
func TestAUsersRoleOnAProjectIsTheOneItsSpaceGives(t *testing.T) {
	ctx := t.Context()
	o, _, p := acmeShop(t)
	member(t, o, "u2", "", Viewer)

	r, err := o.RoleOn(ctx, p.ID, "u1")
	require.NoError(t, err)
	require.Equal(t, Owner, r)
	r, err = o.RoleOn(ctx, p.ID, "u2")
	require.NoError(t, err)
	require.Equal(t, Viewer, r)
	_, err = o.RoleOn(ctx, p.ID, "u3")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = o.RoleOn(ctx, "nobody", "u1")
	require.ErrorIs(t, err, ErrNotFound)

	_, err = openOrgs(t).RoleOn(ctx, p.ID, "u1")
	require.ErrorIs(t, err, ErrNotFound, "before the tables are made there is no project")
}

// An import makes the project, or takes the one of its name, and links it each
// repository not linked yet, the first its main one, keeping nothing for them.
func TestAnImportLinksItsRepositoriesAndKeepsNoCredentials(t *testing.T) {
	ctx := t.Context()
	o, v, _ := acmeShop(t)

	p, err := o.Import(ctx, "u1", "acme", "", "store", "GitHub.com/Acme/Shop", codeRepo)
	require.NoError(t, err)
	require.NotEmpty(t, p.ID)
	ls, err := o.Links(ctx, "u1", p.ID)
	require.NoError(t, err)
	require.Equal(t, []string{shopRepo, codeRepo}, names(ls, func(l Link) string { return l.Repository }))
	require.True(t, ls[0].Main)
	require.False(t, ls[1].Main)
	require.Zero(t, ls[0].Proven, "pending until it is proven")
	require.Empty(t, v.keys(), "nothing is kept for an imported link")

	again, err := o.Import(ctx, "u1", "acme", "", "store", shopRepo, "github.com/acme/more")
	require.NoError(t, err)
	require.Equal(t, p.ID, again.ID, "the project of that name")
	ls, err = o.Links(ctx, "u1", p.ID)
	require.NoError(t, err)
	require.Len(t, ls, 3, "what was linked stays, and what was not is linked")
	require.True(t, ls[0].Main)

	_, err = o.Import(ctx, "u1", "acme", "", "bare")
	require.ErrorIs(t, err, ErrInvalid, "a project is imported from its main repository")
	_, err = o.Import(ctx, "u1", "acme", "", "bad", "not a key")
	require.ErrorIs(t, err, ErrInvalid)
	_, err = o.Import(ctx, "u3", "acme", "", "theirs", shopRepo)
	require.Error(t, err, "importing takes a role in the space")
}

// Forge says whether a link's deploy key reads its repository; a refusal keeps when
// it was first found, until the key reads again.
func TestALinksKeyIsRefusedUntilItReadsAgain(t *testing.T) {
	ctx := t.Context()
	raw := openRawDB(t, true)
	o, _, p := acmeShopOn(t, raw)
	_, err := o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "deploy")
	require.NoError(t, err)
	refused := func() int64 {
		ls, err := o.LinksOf(ctx, p.ID, shopRepo)
		require.NoError(t, err)
		return ls[0].KeyRefused
	}
	require.Zero(t, refused(), "a new link's key is not refused")

	require.NoError(t, o.KeyRead(ctx, p.ID, "GitHub.com/Acme/Shop", true))
	since := refused()
	require.NotZero(t, since)
	require.NoError(t, o.KeyRead(ctx, p.ID, shopRepo, true))
	require.Equal(t, since, refused(), "refused since it first was")
	require.NoError(t, o.KeyRead(ctx, p.ID, shopRepo, false))
	require.Zero(t, refused())
	require.NoError(t, o.KeyRead(ctx, p.ID, shopRepo, false))
	require.Zero(t, refused())

	require.ErrorIs(t, o.KeyRead(ctx, p.ID, codeRepo, true), ErrNotFound, "no such link")
	require.ErrorIs(t, o.KeyRead(ctx, p.ID, "not a key", true), ErrInvalid)
	require.NoError(t, raw.Close())
	require.Error(t, o.KeyRead(ctx, p.ID, shopRepo, true))
}

// Forge proves a link once; the time it did is kept.
func TestALinkIsProvenOnce(t *testing.T) {
	ctx := t.Context()
	raw := openRawDB(t, true)
	o, _, p := acmeShopOn(t, raw)
	_, err := o.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "deploy")
	require.NoError(t, err)

	require.NoError(t, o.Prove(ctx, p.ID, "GitHub.com/Acme/Shop"))
	ls, err := o.LinksOf(ctx, p.ID, shopRepo)
	require.NoError(t, err)
	proven := ls[0].Proven
	require.NotZero(t, proven)
	require.NoError(t, o.Prove(ctx, p.ID, shopRepo))
	ls, err = o.LinksOf(ctx, p.ID, shopRepo)
	require.NoError(t, err)
	require.Equal(t, proven, ls[0].Proven, "proven when it first was")

	require.ErrorIs(t, o.Prove(ctx, p.ID, codeRepo), ErrNotFound, "no such link")
	require.ErrorIs(t, o.Prove(ctx, p.ID, "not a key"), ErrInvalid)

	require.NoError(t, raw.Close())
	require.Error(t, o.Prove(ctx, p.ID, shopRepo))
	_, err = o.Import(ctx, "u1", "acme", "", "store", shopRepo)
	require.Error(t, err)
}
