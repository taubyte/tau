package linked

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/git/repokey"
	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/auth/projects"
)

// linksMap is auth's links' credentials: (project, repository) to its record.
type linksMap map[[2]string]*authv2.LinkCredentials

func (m linksMap) Of(_ context.Context, project, repository string) (*authv2.LinkCredentials, error) {
	rec, ok := m[[2]string{project, repokey.Normalise(repository)}]
	if !ok {
		return nil, orgs.ErrNoCredentials
	}
	return rec, nil
}

type brokenLinks struct{}

func (brokenLinks) Of(context.Context, string, string) (*authv2.LinkCredentials, error) {
	return nil, errors.New("auth unreachable")
}

const (
	linkedID   = "QmLinkedProject"
	linkedCfg  = "github.com/acme/config"
	linkedCode = "github.com/acme/code"
)

func table(t *testing.T) (Projects, projects.Projects) {
	t.Helper()
	r := authmock.New().Projects()
	return Projects{Table: r}, r
}

func linkedTable(t *testing.T) Projects {
	t.Helper()
	p, _ := table(t)
	_, err := p.Table.LinkProject(t.Context(), projects.Link{
		Project: linkedID, Config: linkedCfg, Code: []string{linkedCode}, Claimant: "github.com/1",
	})
	require.NoError(t, err)
	return p
}

func TestTheProjectTableAnswersBothBuildRoles(t *testing.T) {
	p := linkedTable(t)
	ctx := t.Context()

	id, err := p.Project(ctx, linkedCode)
	require.NoError(t, err)
	require.Equal(t, linkedID, id)

	_, err = p.Project(ctx, "github.com/nobody/here")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "plm reads an unlinked repository as NotFound")

	for repo, want := range map[string]bool{linkedCfg: true, linkedCode: false, "github.com/nobody/here": false} {
		got, err := p.Configures(ctx, linkedID, repo)
		require.NoError(t, err)
		require.Equal(t, want, got, repo)
	}
	got, err := p.Configures(ctx, "QmAnotherProject", linkedCfg)
	require.NoError(t, err)
	require.False(t, got, "configuring one project is not configuring another")

	main, err := p.MainRepository(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, linkedCfg, main, "a bare path is the configuration repository, not a code one")

	repos, err := p.Repositories(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, []string{linkedCfg, linkedCode}, repos)

	_, err = p.Repositories(ctx, "QmNobody")
	require.ErrorIs(t, err, projects.ErrNotLinked)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// SEVERAL CODE REPOSITORIES, in an order that is not sorted: the bare path is
	// still the configuration repository, never the first of them.
	_, err = p.Table.LinkProject(ctx, projects.Link{Project: "QmManyCode", Config: "github.com/acme/many-config",
		Code: []string{"github.com/acme/zeta", "github.com/acme/alpha", "github.com/acme/mid"}, Claimant: "github.com/1"})
	require.NoError(t, err)
	main, err = p.MainRepository(ctx, "QmManyCode")
	require.NoError(t, err)
	require.Equal(t, "github.com/acme/many-config", main)
	_, err = p.MainRepository(ctx, "QmNobody")
	require.Error(t, err)
}

func TestTheProjectTableHoldsRoles(t *testing.T) {
	p := linkedTable(t)
	ctx := t.Context()

	role, err := p.Role(ctx, linkedID, "github.com/1")
	require.NoError(t, err)
	require.Equal(t, projects.RoleOwner, role)
	_, err = p.Role(ctx, "QmNobody", "github.com/1")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	role, err = p.Role(ctx, linkedID, "bob")
	require.NoError(t, err)
	require.Equal(t, projects.RoleNone, role)
}

// unreached is a table no node answers for.
type unreached struct{ err error }

func (u unreached) LinkProject(context.Context, projects.Link) (projects.ProjectRecord, error) {
	return projects.ProjectRecord{}, u.err
}

func (u unreached) Project(context.Context, string) (projects.ProjectRecord, error) {
	return projects.ProjectRecord{}, u.err
}

func (u unreached) Repository(context.Context, string) (projects.RepositoryRecord, error) {
	return projects.RepositoryRecord{}, u.err
}

func (u unreached) ProjectsOf(context.Context, string) ([]projects.ProjectRecord, error) {
	return nil, u.err
}

func (u unreached) ListProjects(context.Context) ([]projects.ProjectRecord, error) {
	return nil, u.err
}

func (u unreached) GrantRole(context.Context, string, string, projects.Role, string) (projects.Grant, error) {
	return projects.Grant{}, u.err
}

func (u unreached) Revoke(context.Context, string, string, string) error { return u.err }

func (u unreached) Grants(context.Context, string) ([]projects.Grant, error) { return nil, u.err }

func (u unreached) RoleOf(context.Context, string, string) (projects.Role, error) {
	return projects.RoleNone, u.err
}

func TestWithNoAuthTheTableSaysSo(t *testing.T) {
	gone := errors.New("auth is not reachable")
	p := Projects{Table: unreached{gone}}
	ctx := t.Context()

	_, err := p.Project(ctx, linkedCode)
	require.ErrorIs(t, err, gone)
	_, err = p.Configures(ctx, linkedID, linkedCfg)
	require.ErrorIs(t, err, gone)
	_, err = p.Repositories(ctx, linkedID)
	require.ErrorIs(t, err, gone)
	_, err = p.LinkedRepositories(ctx)
	require.ErrorIs(t, err, gone)
	_, err = p.Role(ctx, linkedID, "x")
	require.ErrorIs(t, err, gone)

	_, err = Credentials{Projects: p, Links: linksMap{}}.DeployKey(ctx, linkedCode)
	require.ErrorIs(t, err, gone)
}

func TestADeployKeyIsReadFromAuthByRepository(t *testing.T) {
	p := linkedTable(t)
	ctx := t.Context()

	links := linksMap{}
	c := Credentials{Projects: p, Links: links}

	key, err := c.DeployKey(ctx, linkedCode)
	require.NoError(t, err)
	require.Empty(t, key, "none set clones with none — a public repository")

	key, err = c.DeployKey(ctx, "github.com/nobody/here")
	require.NoError(t, err)
	require.Empty(t, key)

	links[[2]string{linkedID, linkedCode}] = &authv2.LinkCredentials{DeployKey: "-----BEGIN OPENSSH PRIVATE KEY-----"}
	key, err = c.DeployKey(ctx, "github.com/ACME/code")
	require.NoError(t, err)
	require.Equal(t, "-----BEGIN OPENSSH PRIVATE KEY-----", key)

	_, err = Credentials{Projects: p, Links: brokenLinks{}}.DeployKey(ctx, linkedCode)
	require.Error(t, err)

	_, _, err = Credentials{Projects: p}.Of(ctx, linkedID, linkedCode)
	require.ErrorIs(t, err, ErrNoLinks, "no auth is not a link with no credentials")
}

func TestLinkedRepositoriesIsEveryRepositoryOfEveryProject(t *testing.T) {
	p, r := table(t)
	ctx := t.Context()

	repos, err := p.LinkedRepositories(ctx)
	require.NoError(t, err)
	require.Empty(t, repos, "an empty table links nothing")

	_, err = p.Table.LinkProject(ctx, projects.Link{Project: linkedID, Config: linkedCfg, Code: []string{linkedCode}, Claimant: "github.com/1"})
	require.NoError(t, err)
	_, err = p.Table.LinkProject(ctx, projects.Link{Project: "QmConfigOnly", Config: "github.com/acme/other", Claimant: "github.com/2"})
	require.NoError(t, err)

	repos, err = p.LinkedRepositories(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{linkedCfg, linkedCode, "github.com/acme/other"}, repos)

	// A table the register cannot scan is an error, not an empty listing a resync
	// would read as "nothing to compare".
	broken := errors.New("store unreachable")
	p.Table = unlisting{Projects: r, err: broken}
	repos, err = p.LinkedRepositories(ctx)
	require.ErrorIs(t, err, broken)
	require.Nil(t, repos)
}

func TestALinksCredentialsCarryTheHookSecretTheyReplaced(t *testing.T) {
	ctx := t.Context()
	at := time.Unix(1700000000, 0).UnixNano()
	c := Credentials{Projects: linkedTable(t), Links: linksMap{
		{linkedID, linkedCode}: {HookSecret: []byte("new"), PreviousHookSecret: []byte("old"), ReplacedAt: at},
	}}
	rec, found, err := c.Of(ctx, linkedID, linkedCode)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []byte("new"), rec.GetHookSecret())
	require.Equal(t, []byte("old"), rec.GetPreviousHookSecret())
	require.Equal(t, at, rec.GetReplacedAt())

	_, found, err = c.Of(ctx, linkedID, "github.com/acme/unlinked")
	require.NoError(t, err)
	require.False(t, found, "a link with no credentials is nothing kept, not an error")

	_, _, err = Credentials{Projects: c.Projects, Links: brokenLinks{}}.Of(ctx, linkedID, linkedCode)
	require.ErrorContains(t, err, "auth unreachable")
}

// unlisting is a project table that cannot be scanned.
type unlisting struct {
	projects.Projects
	err error
}

func (u unlisting) ListProjects(context.Context) ([]projects.ProjectRecord, error) {
	return nil, u.err
}
