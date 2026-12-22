package linked

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	auth "github.com/taubyte/tau/services/auth/client"
	authmock "github.com/taubyte/tau/services/auth/mock"
)

const (
	linkedID   = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192"
	linkedCfg  = "github.com/acme/config"
	linkedCode = "github.com/acme/code"
)

func linkedLinks() *authmock.Links {
	l := authmock.NewLinks()
	l.Link(linkedID, linkedCfg, linkedCode)
	l.Grant(linkedID, "alice", auth.Owner)
	return l
}

func TestTheLinksAnswerBothBuildRoles(t *testing.T) {
	l := linkedLinks()
	p := Projects{Links: l}
	ctx := t.Context()

	ids, err := p.Projects(ctx, linkedCode)
	require.NoError(t, err)
	require.Equal(t, []string{linkedID}, ids)

	_, err = p.Projects(ctx, "github.com/nobody/here")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "plm reads an unlinked repository as NotFound")

	for repo, want := range map[string]bool{linkedCfg: true, linkedCode: false} {
		got, err := p.Linking(ctx, repo)
		require.NoError(t, err)
		require.Equal(t, []Project{{ID: linkedID, Configures: want}}, got, repo)
	}
	l.Link("another", "github.com/acme/another-config", linkedCfg)
	got, err := p.Linking(ctx, linkedCfg)
	require.NoError(t, err)
	require.Equal(t, []Project{{ID: linkedID, Configures: true}, {ID: "another"}}, got, "configuring one project is not configuring another")

	rec, err := p.ProjectRecord(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, Record{ID: linkedID, Config: linkedCfg, Code: []string{linkedCode}}, rec)

	_, err = p.ProjectRecord(ctx, "nobody")
	require.ErrorIs(t, err, ErrNotLinked)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// SEVERAL CODE REPOSITORIES, in an order that is not sorted: the configuration is
	// still the main repository, never the first of them.
	l.Link("many", "github.com/acme/many-config", "github.com/acme/zeta", "github.com/acme/alpha", "github.com/acme/mid")
	rec, err = p.ProjectRecord(ctx, "many")
	require.NoError(t, err)
	require.Equal(t, "github.com/acme/many-config", rec.Config)
	require.ElementsMatch(t, []string{"github.com/acme/zeta", "github.com/acme/alpha", "github.com/acme/mid"}, rec.Code)

	// A PROJECT WHOSE MAIN REPOSITORY IS PENDING is not linked, its code repositories
	// proven or not.
	l.Pending("headless", "github.com/acme/headless")
	l.Link("headless", "github.com/acme/headless-code")
	_, err = p.ProjectRecord(ctx, "headless")
	require.ErrorIs(t, err, ErrNotLinked)
}

func TestALinkForgeHasNotProvenBuildsNothing(t *testing.T) {
	l := linkedLinks()
	l.Pending("pending", "github.com/acme/pending")
	l.Pending(linkedID, "github.com/acme/unproven")
	p := Projects{Links: l}
	ctx := t.Context()

	_, err := p.Projects(ctx, "github.com/acme/pending")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a pending link admits no push")
	_, err = p.Linking(ctx, "github.com/acme/pending")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a pending link configures nothing")
	_, err = p.ProjectRecord(ctx, "pending")
	require.ErrorIs(t, err, ErrNotLinked)

	rec, err := p.ProjectRecord(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, []string{linkedCode}, rec.Code, "a pending code repository gates nothing")
}

func TestARoleIsTheOneAuthGives(t *testing.T) {
	p := Projects{Links: linkedLinks()}
	ctx := t.Context()

	role, err := p.Role(ctx, linkedID, "alice")
	require.NoError(t, err)
	require.Equal(t, auth.Owner, role)
	_, err = p.Role(ctx, linkedID, "bob")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "no role is no project")
}

func TestWithNoAuthTheLinksSaySo(t *testing.T) {
	gone := errors.New("auth is not reachable")
	l := authmock.NewLinks()
	l.Fail(gone)
	p := Projects{Links: l}
	ctx := t.Context()

	_, err := p.Projects(ctx, linkedCode)
	require.ErrorIs(t, err, gone)
	_, err = p.Linking(ctx, linkedCfg)
	require.ErrorIs(t, err, gone)
	_, err = p.ProjectRecord(ctx, linkedID)
	require.ErrorIs(t, err, gone)
	_, err = p.Role(ctx, linkedID, "x")
	require.ErrorIs(t, err, gone)

	_, err = Projects{}.Linking(ctx, linkedCfg)
	require.ErrorIs(t, err, ErrNoLinks, "no auth is not a repository linked to nothing")
	_, err = Projects{}.Role(ctx, linkedID, "x")
	require.ErrorIs(t, err, ErrNoLinks)
}
