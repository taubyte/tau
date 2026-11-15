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
	load        int
}

// band is where handling sits against the policy's load: under a quarter of it,
// under it, or past it. A report whose handling changes band tells readers, since
// how many nodes should hold a resource moves with it.
func (p policy) band(handling uint64) int {
	switch {
	case p.load <= 0 || handling >= uint64(p.load):
		return 2
	case handling*4 < uint64(p.load):
		return 0
	}
	return 1
}

// carriers is how many of a resource's candidates should hold it: one when none
// does, one more when every node holding it is past the load, one fewer when every
// one is under a quarter of it.
func (p policy) carriers(cs []candidate) int {
	holders := map[string]uint64{}
	for _, c := range cs {
		if c.holds {
			holders[c.peer] = c.handling
		}
	}
	if len(holders) == 0 {
		return min(1, len(cs))
	}
	busy, idle := true, true
	for _, h := range holders {
		busy = busy && p.band(h) == 2
		idle = idle && p.band(h) == 0
	}
	n := len(holders)
	switch {
	case busy:
		n++
	case idle && n > 1:
		n--
	}
	nodes := map[string]bool{}
	for _, c := range cs {
		nodes[c.peer] = true
	}
	return min(n, len(nodes))
}

func (srv *server) policy(ctx context.Context) policy {
	d := settings.Defaults()
	p := policy{candidates: d.PlacementCandidates, stale: d.PlacementStale, gone: d.PlacementGone, load: d.PlacementLoad}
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
	if r.PlacementLoad > 0 {
		p.load = r.PlacementLoad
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
