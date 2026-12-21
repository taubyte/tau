package builder

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	authService "github.com/taubyte/tau/services/auth"
)

// links is auth's links as a run reads them: a project's names, its main repository,
// and the deploy key a link keeps.
type links struct {
	auth *authService.Links
}

// Named is a project's name and its org's.
func (l links) Named(ctx context.Context, projectID string) (org, project string, err error) {
	return l.auth.Named(ctx, projectID)
}

// MainRepository is the repository a bare-path resource is built from: the project's
// main repository, once forge proved its link. Code repositories are built from only
// when a source names them.
func (l links) MainRepository(ctx context.Context, projectID string) (string, error) {
	linked, err := l.auth.Linked(ctx, projectID, "")
	if err != nil {
		return "", err
	}
	for _, link := range linked {
		if link.GetMain() && link.GetProvenUnix() != 0 {
			return link.GetRepository(), nil
		}
	}
	return "", connect.NewError(connect.CodeNotFound, fmt.Errorf("builder: %s has no main repository linked", projectID))
}

// DeployKey is the deploy key, private half, of a project's link to a repository:
// each project sharing a repository installed a key of its own. A link with no key
// kept is cloned with none — which is what a public repository needs, and what
// makes a private one fail at the clone with the forge's own refusal.
func (l links) DeployKey(ctx context.Context, projectID, repositoryKey string) (string, error) {
	rec, err := l.auth.Of(ctx, projectID, repositoryKey)
	switch {
	case errors.Is(err, authService.ErrNoCredentials):
		return "", nil
	case err != nil:
		return "", err
	}
	return rec.GetDeployKey(), nil
}
