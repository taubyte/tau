package worker

import (
	"context"
	"errors"
	"fmt"

	registry "github.com/taubyte/tau/services/registry/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// ErrNotBuilt is a resource the platform builds and nothing has built yet.
//
// IT IS NOT THE REGISTRY'S NotFound, deliberately: what a gateway tells a caller
// follows the error's code, and a deployment missing its artifact is a broken site
// (502), not a name nobody serves (404).
var ErrNotBuilt = errors.New("worker: nothing has built this resource yet")

// Artifacts is where this worker looks a built resource's artifact up: the artifact
// its deployment's revision names, as the registry's index says where it is kept.
func (n *Service) Artifacts() engine.Artifacts {
	if n.lookup != nil {
		return n.lookup
	}
	return built{index: n.index}
}

// built is the artifact a revision names, resolved through the registry's index as
// this worker caches it.
type built struct{ index *registry.Index }

func (b built) Artifact(ctx context.Context, id registry.Identity) (string, error) {
	if id.Commit == "" {
		return "", fmt.Errorf("%w: %s/%s's %s", ErrNotBuilt, id.Project, id.Environment, id.Resource)
	}
	a, err := b.index.Resolve(ctx, id)
	if errors.Is(err, registry.ErrNotFound) {
		return "", fmt.Errorf("%w: %s/%s's %s runs %s, which the registry does not keep", ErrNotBuilt, id.Project, id.Environment, id.Resource, id.Commit)
	}
	if err != nil {
		return "", err
	}
	return a.CID, nil
}
