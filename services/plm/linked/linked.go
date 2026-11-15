// Package linked is what a link wrote, as build's two halves read it: auth's project
// table and the credentials auth keeps for the link.
package linked

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/auth/projects"
)

// Projects is auth's project table as build reads and writes it.
type Projects struct {
	Table projects.Projects
}

// notLinked is ErrNotLinked as the connect NotFound every build caller already
// reads as "this cloud has no such thing", with the table's words kept.
func notLinked(err error) error {
	if errors.Is(err, projects.ErrNotLinked) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	return err
}

// Project is the project a repository belongs to: build's admission check on
// a push.
func (p Projects) Project(ctx context.Context, repositoryKey string) (string, error) {
	rec, err := p.Table.Repository(ctx, repositoryKey)
	if err != nil {
		return "", notLinked(err)
	}
	return rec.Project, nil
}

// Configures says whether a repository is a project's configuration: the one whose
// pushes are deploys.
func (p Projects) Configures(ctx context.Context, projectID, repositoryKey string) (bool, error) {
	rec, err := p.Table.Repository(ctx, repositoryKey)
	if errors.Is(err, projects.ErrNotLinked) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return rec.Project == projectID && rec.Configures, nil
}

// MainRepository is the repository a bare-path resource is built from: the
// configuration repository the project is claimed by. Code repositories are built
// from only when a source names them.
func (p Projects) MainRepository(ctx context.Context, projectID string) (string, error) {
	rec, err := p.ProjectRecord(ctx, projectID)
	if err != nil {
		return "", err
	}
	return rec.Config, nil
}

// Repositories is every repository that gates a project.
func (p Projects) Repositories(ctx context.Context, projectID string) ([]string, error) {
	rec, err := p.ProjectRecord(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return rec.Repositories(), nil
}

// ProjectRecord is one project as the table holds it.
func (p Projects) ProjectRecord(ctx context.Context, projectID string) (projects.ProjectRecord, error) {
	rec, err := p.Table.Project(ctx, projectID)
	return rec, notLinked(err)
}

// Role is a user's role on a project.
func (p Projects) Role(ctx context.Context, projectID, user string) (projects.Role, error) {
	role, err := p.Table.RoleOf(ctx, projectID, user)
	return role, notLinked(err)
}

// LinkedRepositories is every repository of every linked project: what a
// reconnected forge event stream compares heads for.
func (p Projects) LinkedRepositories(ctx context.Context) ([]string, error) {
	recs, err := p.Table.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, rec := range recs {
		out = append(out, rec.Repositories()...)
	}
	return out, nil
}

// Links is where a link's credentials are read: auth keeps them, and serves them to
// the cloud's own services (auth.LinkCredentialsOn).
type Links interface {
	Of(ctx context.Context, project, repository string) (*authv1.LinkCredentials, error)
}

// ErrNoLinks is a cloud with nothing to read a link's credentials from.
var ErrNoLinks = errors.New("linked: no auth to read a link's credentials from")

// Credentials reads what a link keeps.
type Credentials struct {
	Projects Projects
	Links    Links
}

// Of is one link's credentials, or false when none are kept for it.
func (c Credentials) Of(ctx context.Context, project, repository string) (*authv1.LinkCredentials, bool, error) {
	if c.Links == nil {
		return nil, false, ErrNoLinks
	}
	rec, err := c.Links.Of(ctx, project, repository)
	switch {
	case errors.Is(err, orgs.ErrNoCredentials):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return rec, true, nil
}

// DeployKey is a repository's deploy key, private half. A repository no project
// owns, or one with no key set, is cloned with none — which is what a public
// repository needs, and what makes a private one fail at the clone with the forge's
// own refusal.
func (c Credentials) DeployKey(ctx context.Context, repositoryKey string) (string, error) {
	project, err := c.Projects.Project(ctx, repositoryKey)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	rec, found, err := c.Of(ctx, project, repositoryKey)
	if err != nil || !found {
		return "", err
	}
	return rec.GetDeployKey(), nil
}
