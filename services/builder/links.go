package builder

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	auth "github.com/taubyte/tau/services/auth/client"
)

// links is auth's links as a run reads them: a project's main repository, and the
// deploy key a link keeps. A link's hook secret is forge's, and a run has no way to
// ask for it.
type links struct {
	auth linked
}

// linked is what a run reads of auth's links.
type linked interface {
	Linked(ctx context.Context, project, repository string) ([]*authv1.RepositoryLink, error)
	DeployKey(ctx context.Context, project, repository string) (string, error)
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
	key, err := l.auth.DeployKey(ctx, projectID, repositoryKey)
	if errors.Is(err, auth.ErrNoCredentials) {
		return "", nil
	}
	return key, err
}
