package linked

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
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

	main, err := p.MainRepository(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, linkedCfg, main, "a bare path is the configuration repository, not a code one")

	repos, err := p.Repositories(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, []string{linkedCfg, linkedCode}, repos)

	_, err = p.Repositories(ctx, "nobody")
	require.ErrorIs(t, err, ErrNotLinked)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// SEVERAL CODE REPOSITORIES, in an order that is not sorted: the bare path is
	// still the configuration repository, never the first of them.
	l.Link("many", "github.com/acme/many-config", "github.com/acme/zeta", "github.com/acme/alpha", "github.com/acme/mid")
	main, err = p.MainRepository(ctx, "many")
	require.NoError(t, err)
	require.Equal(t, "github.com/acme/many-config", main)
	_, err = p.MainRepository(ctx, "nobody")
	require.Error(t, err)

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

	repos, err := p.Repositories(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, []string{linkedCfg, linkedCode}, repos, "a pending code repository gates nothing")

	all, err := p.LinkedRepositories(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{linkedCfg, linkedCode}, all)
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
	_, err = p.Repositories(ctx, linkedID)
	require.ErrorIs(t, err, gone)
	_, err = p.MainRepository(ctx, linkedID)
	require.ErrorIs(t, err, gone)
	_, err = p.LinkedRepositories(ctx)
	require.ErrorIs(t, err, gone)
	_, err = p.Role(ctx, linkedID, "x")
	require.ErrorIs(t, err, gone)

	_, err = Credentials{Projects: p}.DeployKey(ctx, linkedID, linkedCode)
	require.ErrorIs(t, err, gone)
}

func TestADeployKeyIsReadFromAuthByProjectAndRepository(t *testing.T) {
	l := linkedLinks()
	ctx := t.Context()
	c := Credentials{Projects: Projects{Links: l}}

	key, err := c.DeployKey(ctx, linkedID, linkedCode)
	require.NoError(t, err)
	require.Empty(t, key, "none set clones with none — a public repository")

	key, err = c.DeployKey(ctx, linkedID, "github.com/nobody/here")
	require.NoError(t, err)
	require.Empty(t, key)

	l.Keep(linkedID, linkedCode, &authv1.LinkCredentials{DeployKey: "-----BEGIN OPENSSH PRIVATE KEY-----"})
	key, err = c.DeployKey(ctx, linkedID, linkedCode)
	require.NoError(t, err)
	require.Equal(t, "-----BEGIN OPENSSH PRIVATE KEY-----", key)

	// A SECOND PROJECT ON THE SAME REPOSITORY clones with its own key, never the
	// first's.
	const other = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f7081ff"
	l.Link(other, "github.com/acme/other-config", linkedCode)
	key, err = c.DeployKey(ctx, other, linkedCode)
	require.NoError(t, err)
	require.Empty(t, key, "the second project kept no key, so it is not handed the first's")
	l.Keep(other, linkedCode, &authv1.LinkCredentials{DeployKey: "other key"})
	key, err = c.DeployKey(ctx, other, linkedCode)
	require.NoError(t, err)
	require.Equal(t, "other key", key)

	ids, err := c.Projects.Projects(ctx, linkedCode)
	require.NoError(t, err)
	require.Equal(t, []string{linkedID, other}, ids, "a repository belongs to every project it is linked to")

	_, _, err = Credentials{}.Of(ctx, linkedID, linkedCode)
	require.ErrorIs(t, err, ErrNoLinks, "no auth is not a link with no credentials")
}

// unreadable is links whose credentials cannot be read, though the links can.
type unreadable struct{ *authmock.Links }

func (unreadable) Of(context.Context, string, string) (*authv1.LinkCredentials, error) {
	return nil, errors.New("auth unreachable")
}

func TestALinksCredentialsCarryTheHookSecretTheyReplaced(t *testing.T) {
	ctx := t.Context()
	at := time.Unix(1700000000, 0).UnixNano()
	l := linkedLinks()
	l.Keep(linkedID, linkedCode, &authv1.LinkCredentials{HookSecret: []byte("new"), PreviousHookSecret: []byte("old"), ReplacedAt: at})
	c := Credentials{Projects: Projects{Links: l}}
	rec, found, err := c.Of(ctx, linkedID, linkedCode)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []byte("new"), rec.GetHookSecret())
	require.Equal(t, []byte("old"), rec.GetPreviousHookSecret())
	require.Equal(t, at, rec.GetReplacedAt())

	_, found, err = c.Of(ctx, linkedID, "github.com/acme/unlinked")
	require.NoError(t, err)
	require.False(t, found, "a link with no credentials is nothing kept, not an error")

	broken := Credentials{Projects: Projects{Links: unreadable{l}}}
	_, _, err = broken.Of(ctx, linkedID, linkedCode)
	require.ErrorContains(t, err, "auth unreachable")
	_, err = broken.DeployKey(ctx, linkedID, linkedCode)
	require.ErrorContains(t, err, "auth unreachable")
}
