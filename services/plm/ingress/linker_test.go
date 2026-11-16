package ingress

import (
	"context"
	"strings"
	"testing"

	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/plm/linked"
)

// linker is auth's links in memory, read as plm reads them, so a role the routes
// answer is the links' answer and not a fake's idea of one. It is both the Linker
// and the Projects.
type linker struct {
	linked.Projects
	links *authmock.Links
}

func newLinker(t *testing.T) *linker {
	t.Helper()
	l := authmock.NewLinks()
	return &linker{Projects: linked.Projects{Links: l}, links: l}
}

// linkedTestProject is links in which testUser linked testProject, made of
// testRepoKey, and owns it.
func linkedTestProject(t *testing.T) *linker {
	t.Helper()
	l := newLinker(t)
	l.links.Link(testProject, testRepoKey)
	l.links.Grant(testProject, testUser, orgs.Owner)
	return l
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
