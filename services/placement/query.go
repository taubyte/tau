package placement

import (
	"context"
	"errors"
	"time"

	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/cm/settings"
	"github.com/taubyte/tau/services/manifests"
)

// policy is the region's placement settings, cm's (D14), each a default where cm
// answers none.
type policy struct {
	candidates  int
	stale, gone time.Duration
}

func (srv *server) policy(ctx context.Context) policy {
	d := settings.Defaults()
	p := policy{candidates: d.PlacementCandidates, stale: d.PlacementStale, gone: d.PlacementGone}
	r, err := srv.region.Settings(ctx)
	if err != nil {
		return p
	}
	if r.PlacementCandidates > 0 {
		p.candidates = r.PlacementCandidates
	}
	if r.PlacementStale > 0 {
		p.stale = r.PlacementStale
	}
	if r.PlacementGone > 0 {
		p.gone = r.PlacementGone
	}
	return p
}

// allowed is whether resource may run in this region, as the manifests say: a
// project's deployment must be published in this region's view, and a resource of
// it must be in that view, which holds only what the author placed here. What is
// not a project's, such as a gateway's host, is not the manifests' to say.
func (srv *server) allowed(ctx context.Context, resource string) (bool, string, error) {
	project, environment, id := specs.SplitHandle(resource)
	if project == "" || environment == "" {
		return true, "", nil
	}
	p, _, err := srv.projects.At(ctx, manifests.Deployment{Project: project, Environment: environment})
	switch {
	case errors.Is(err, manifests.ErrNotPublished), errors.Is(err, manifests.ErrNoView):
		return false, "not deployed in this region", nil
	case err != nil:
		return false, "", err
	}
	if id == "" {
		return true, "", nil
	}
	if _, _, _, ok := p.Locate(id); !ok {
		return false, "not placed in this region", nil
	}
	return true, "", nil
}
