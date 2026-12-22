// Package linked is what a link wrote, as plm reads it from auth: the projects a
// repository is linked to, the repositories of each, and a user's role on one.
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

// Links is auth's links as plm reads them (auth's client Links): a project's or a
// repository's, every one when neither is named, and a user's role on a project.
type Links interface {
	Linked(ctx context.Context, project, repository string) ([]*authv1.RepositoryLink, error)
	Role(ctx context.Context, project, user string) (auth.Role, error)
}

// Projects is auth's links as plm reads them by project: only proven ones, since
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

// Record is one project's links: its main repository, which is its configuration,
// and its code repositories.
type Record struct {
	ID     string
	Config string
	Code   []string
}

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
	if p.Links == nil {
		return 0, ErrNoLinks
	}
	return p.Links.Role(ctx, projectID, user)
}

// ErrNoLinks is a cloud with no auth to read links from.
var ErrNoLinks = errors.New("linked: no auth to read links from")
