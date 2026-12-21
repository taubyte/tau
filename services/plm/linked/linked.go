// Package linked is what a link wrote, as build's two halves read it from auth: the
// repositories linked to each project, a user's role on one, and the credentials kept
// for a link.
package linked

import (
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	auth "github.com/taubyte/tau/services/auth/client"
)

// ErrNotLinked is a project or a repository no link names.
var ErrNotLinked = errors.New("linked: not linked")

// Links is auth's links as build reads them (auth.LinksOn): a project's or a
// repository's, every one when neither is named, a user's role on a project,
// and a link's credentials.
type Links interface {
	Linked(ctx context.Context, project, repository string) ([]*authv1.RepositoryLink, error)
	Role(ctx context.Context, project, user string) (auth.Role, error)
	Of(ctx context.Context, project, repository string) (*authv1.LinkCredentials, error)
	Named(ctx context.Context, project string) (org, name string, err error)
}

// Projects is auth's links as build reads them by project: only proven ones, since
// a link builds nothing until forge proves it.
type Projects struct {
	Links Links
}

func (p Projects) proven(ctx context.Context, project, repository string) ([]*authv1.RepositoryLink, error) {
	if p.Links == nil {
		return nil, ErrNoLinks
	}
	ls, err := p.Links.Linked(ctx, project, repository)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ls, func(l *authv1.RepositoryLink) bool { return l.GetProvenUnix() == 0 }), nil
}

// notLinked is ErrNotLinked as the connect NotFound every build caller already reads
// as "this cloud has no such thing".
func notLinked(what string) error {
	return connect.NewError(connect.CodeNotFound, errors.Join(ErrNotLinked, errors.New(what)))
}

// Project is a project a repository is linked to, and whether the repository is its
// configuration: its main repository, whose pushes are deploys.
type Project struct {
	ID         string
	Configures bool
}

// Linking is every project a repository belongs to, in the order of their ids:
// build's admission check on a push, which is queued for each of them.
func (p Projects) Linking(ctx context.Context, repositoryKey string) ([]Project, error) {
	ls, err := p.proven(ctx, "", repositoryKey)
	if err != nil {
		return nil, err
	}
	var out []Project
	for _, l := range ls {
		if l.GetProject() == "" {
			continue
		}
		if i := slices.IndexFunc(out, func(o Project) bool { return o.ID == l.GetProject() }); i >= 0 {
			out[i].Configures = out[i].Configures || l.GetMain()
			continue
		}
		out = append(out, Project{ID: l.GetProject(), Configures: l.GetMain()})
	}
	slices.SortFunc(out, func(a, b Project) int { return strings.Compare(a.ID, b.ID) })
	if len(out) == 0 {
		return nil, notLinked(repositoryKey + " is linked to no project")
	}
	return out, nil
}

// Projects is the ids of every project a repository belongs to, in order.
func (p Projects) Projects(ctx context.Context, repositoryKey string) ([]string, error) {
	linking, err := p.Linking(ctx, repositoryKey)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(linking))
	for i, l := range linking {
		out[i] = l.ID
	}
	return out, nil
}

// Named is a project's name and its org's.
func (p Projects) Named(ctx context.Context, projectID string) (org, project string, err error) {
	if p.Links == nil {
		return "", "", ErrNoLinks
	}
	return p.Links.Named(ctx, projectID)
}

// MainRepository is the repository a bare-path resource is built from: the
// project's main repository. Code repositories are built from only when a source
// names them.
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

// Record is one project's links: its main repository, which is its configuration,
// and its code repositories.
type Record struct {
	ID     string
	Config string
	Code   []string
}

// Repositories is every repository that gates the project, configuration first.
func (r Record) Repositories() []string { return append([]string{r.Config}, r.Code...) }

// ProjectRecord is one project's links. A project with no main repository linked
// is not linked.
func (p Projects) ProjectRecord(ctx context.Context, projectID string) (Record, error) {
	ls, err := p.proven(ctx, projectID, "")
	if err != nil {
		return Record{}, err
	}
	rec := Record{ID: projectID}
	for _, l := range ls {
		if l.GetMain() {
			rec.Config = l.GetRepository()
		} else {
			rec.Code = append(rec.Code, l.GetRepository())
		}
	}
	if rec.Config == "" {
		return Record{}, notLinked(projectID + " has no main repository linked")
	}
	return rec, nil
}

// Role is a user's role on a project.
func (p Projects) Role(ctx context.Context, projectID, user string) (auth.Role, error) {
	return p.Links.Role(ctx, projectID, user)
}

// LinkedRepositories is every repository of every linked project: what a
// reconnected forge event stream compares heads for.
func (p Projects) LinkedRepositories(ctx context.Context) ([]string, error) {
	ls, err := p.proven(ctx, "", "")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range ls {
		if !slices.Contains(out, l.GetRepository()) {
			out = append(out, l.GetRepository())
		}
	}
	return out, nil
}

// ErrNoLinks is a cloud with nothing to read a link's credentials from.
var ErrNoLinks = errors.New("linked: no auth to read a link's credentials from")

// Credentials reads what a link keeps.
type Credentials struct {
	Projects Projects
}

// Of is one link's credentials, or false when none are kept for it.
func (c Credentials) Of(ctx context.Context, project, repository string) (*authv1.LinkCredentials, bool, error) {
	if c.Projects.Links == nil {
		return nil, false, ErrNoLinks
	}
	rec, err := c.Projects.Links.Of(ctx, project, repository)
	switch {
	case errors.Is(err, auth.ErrNoCredentials):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return rec, true, nil
}

// DeployKey is the deploy key, private half, of a project's link to a repository:
// each project sharing a repository installed a key of its own. A link with no key
// kept is cloned with none — which is what a public repository needs, and what
// makes a private one fail at the clone with the forge's own refusal.
func (c Credentials) DeployKey(ctx context.Context, projectID, repositoryKey string) (string, error) {
	rec, found, err := c.Of(ctx, projectID, repositoryKey)
	if err != nil || !found {
		return "", err
	}
	return rec.GetDeployKey(), nil
}
