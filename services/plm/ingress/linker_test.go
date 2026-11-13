package ingress

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/auth/projects"
)

// linker is auth's own project table in memory, so a role the routes answer is
// the table's real answer and not a fake's idea of one. It is both the Linker and
// the Projects.
type linker struct {
	projects.Projects
}

func newLinker(t *testing.T) *linker {
	t.Helper()
	return &linker{Projects: authmock.New().Projects()}
}

// linkedTestProject is a register in which testUser linked testProject, made
// of testRepoKey.
func linkedTestProject(t *testing.T) *linker {
	t.Helper()
	l := newLinker(t)
	_, err := l.Projects.LinkProject(t.Context(), projects.Link{Project: testProject, Config: testRepoKey, Claimant: testUser})
	require.NoError(t, err)
	return l
}

func (l *linker) ProjectRecord(ctx context.Context, id string) (projects.ProjectRecord, error) {
	return l.Projects.Project(ctx, id)
}

func (l *linker) Role(ctx context.Context, project, user string) (projects.Role, error) {
	return l.Projects.RoleOf(ctx, project, user)
}

func (l *linker) Project(ctx context.Context, key string) (string, error) {
	rec, err := l.Projects.Repository(ctx, key)
	return rec.Project, err
}

// users verifies "tok-<name>" as the tau user <name>.
type users struct{}

func (users) Caller(_ context.Context, token string) (string, error) {
	user, ok := strings.CutPrefix(token, "tok-")
	if !ok {
		return "", ErrBadCredential
	}
	return user, nil
}

// registered is an ingress whose project table and callers are the register's
// and users'.
func registered(t *testing.T, opts ...Option) (*harness, *linker) {
	t.Helper()
	return registeredWith(t, Config{}, opts...)
}

func registeredWith(t *testing.T, cfg Config, opts ...Option) (*harness, *linker) {
	t.Helper()
	l := newLinker(t)
	h := newHarness(t, cfg, append([]Option{WithLinker(l), WithProjects(l), WithCallers(users{})}, opts...)...)
	return h, l
}
