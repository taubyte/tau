package hosted

import (
	"context"
	"errors"
	"testing"
	"time"

	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/auth/projects"
	"github.com/taubyte/tau/services/plm/linked"
	"github.com/taubyte/tau/services/register"

	"github.com/stretchr/testify/require"

	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	pkgregister "github.com/taubyte/tau/pkg/register"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/plm/ingress"
)

// linksMap is auth's links' credentials: (project, repository) to its record.
type linksMap map[[2]string]*authv2.LinkCredentials

func (m linksMap) Of(_ context.Context, project, repository string) (*authv2.LinkCredentials, error) {
	rec, ok := m[[2]string{project, repository}]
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

func linkedTable(t *testing.T) linked.Projects {
	t.Helper()
	p := linked.Projects{Table: authmock.New().Projects()}
	_, err := p.Table.LinkProject(t.Context(), projects.Link{
		Project: linkedID, Config: linkedCfg, Code: []string{linkedCode}, Claimant: "github.com/1",
	})
	require.NoError(t, err)
	return p
}

func TestAHookIsTheLinkAndItsSecret(t *testing.T) {
	p := linkedTable(t)
	ctx := t.Context()

	links := linksMap{}
	l := hooks{linked.Credentials{Projects: p, Links: links}}

	_, err := l.Hook(ctx, linkedID)
	require.ErrorIs(t, err, ingress.ErrNoHook, "linked with no secret kept is not a hook")
	_, err = l.Hook(ctx, "QmNobody")
	require.ErrorIs(t, err, ingress.ErrNoHook)

	// EACH REPOSITORY HAS ITS OWN SECRET, and one with none is left out.
	links[[2]string{linkedID, linkedCode}] = &authv2.LinkCredentials{HookSecret: []byte("code-secret")}
	hook, err := l.Hook(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, ingress.Hook{Project: linkedID, Repositories: []ingress.HookRepository{{Key: linkedCode, Secret: []byte("code-secret")}}}, hook)

	links[[2]string{linkedID, linkedCfg}] = &authv2.LinkCredentials{HookSecret: []byte("cfg-secret")}
	hook, err = l.Hook(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, ingress.Hook{Project: linkedID, Repositories: []ingress.HookRepository{
		{Key: linkedCfg, Secret: []byte("cfg-secret")}, {Key: linkedCode, Secret: []byte("code-secret")},
	}}, hook)

	_, err = hooks{linked.Credentials{Projects: p, Links: brokenLinks{}}}.Hook(ctx, linkedID)
	require.Error(t, err)
	require.NotErrorIs(t, err, ingress.ErrNoHook, "an unreachable auth is not an answer")

	_, err = hooks{linked.Credentials{Projects: p}}.Hook(ctx, linkedID)
	require.ErrorIs(t, err, linked.ErrNoLinks)
}

func TestAHookCarriesTheSecretItsSecretReplaced(t *testing.T) {
	p := linkedTable(t)
	at := time.Unix(1700000000, 0)
	links := linksMap{
		{linkedID, linkedCode}: {HookSecret: []byte("new"), PreviousHookSecret: []byte("old"), ReplacedAt: at.UnixNano()},
		{linkedID, linkedCfg}:  {HookSecret: []byte("cfg-secret")},
	}
	hook, err := hooks{linked.Credentials{Projects: p, Links: links}}.Hook(t.Context(), linkedID)
	require.NoError(t, err)
	require.Equal(t, []ingress.HookRepository{
		{Key: linkedCfg, Secret: []byte("cfg-secret")},
		{Key: linkedCode, Secret: []byte("new"), Previous: []byte("old"), Replaced: at},
	}, hook.Repositories)
}

func TestWhatIsPublishedIsReadBackFromTheRegister(t *testing.T) {
	r, err := pkgregister.New(pkgregister.WithStore(pkgregister.NewMemStore()))
	require.NoError(t, err)
	p := published{table: func(context.Context) (register.Table, error) { return r, nil }}

	// A project nobody published has no deployments, and asking is not an error.
	got, err := p.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Empty(t, got)

	compiled := []byte(`{"object":{"id":"QmXnnyufdzAWL5CqZ2RnSNgPbvCc1ALT73s6epPrRnZ1Zd","name":"shop"}}`)
	_, err = r.Publish(t.Context(), pkgregister.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled})
	require.NoError(t, err)

	got, err = p.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, got)
	read, err := p.Compiled(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.JSONEq(t, string(compiled), string(read))
	_, err = p.Compiled(t.Context(), "shop", "preview")
	require.Error(t, err)

	// With no register to ask, it fails rather than answering nothing.
	gone := errors.New("no register is reachable")
	none := published{table: func(context.Context) (register.Table, error) { return nil, gone }}
	_, err = none.Environments(t.Context(), "shop")
	require.ErrorIs(t, err, gone)
	_, err = none.Compiled(t.Context(), "shop", "prod")
	require.ErrorIs(t, err, gone)
}
