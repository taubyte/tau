package worker

import (
	"context"
	"errors"
	"fmt"

	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// ErrNotBuilt is a resource the platform builds and nothing has built yet.
//
// IT IS NOT MANIFESTS' NotFound, deliberately: what a gateway tells a caller follows
// the error's code, and a deployment missing its artifact is a broken site (502), not
// a name nobody serves (404).
var ErrNotBuilt = errors.New("worker: nothing has built this resource yet")

// Artifacts is where this worker looks a built resource's artifact up: the build
// manifests says the resource runs, which plm published when the build succeeded.
func (n *Service) Artifacts() engine.Artifacts {
	if n.lookup != nil {
		return n.lookup
	}
	return built{views: n.views}
}

// built is what manifests says a resource runs, read through what this node keeps of
// manifests. The kind is dropped, since a resource id is unique.
type built struct{ views *manifests.Views }

func (b built) Artifact(ctx context.Context, project, environment, _, resource string) (string, error) {
	a, err := b.views.Artifact(ctx, project, environment, resource)
	if errors.Is(err, manifests.ErrNotBuilt) {
		return "", fmt.Errorf("%w: %s/%s's %s", ErrNotBuilt, project, environment, resource)
	}
	return a.Cid, err
}
