package worker

import (
	"context"
	"errors"
	"time"

	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// reportEvery is how often the worker reports itself to placement, and askFor how
// long a service's first instance on this node waits for placement's permission
// before going ahead without it.
const (
	reportEvery = 10 * time.Second
	askFor      = 2 * time.Second
)

// ErrRefused is a service placement refused this node a new instance of: the
// request goes to the next node it advises.
var ErrRefused = errors.New("worker: placement refused this node a new instance")

// report runs the worker's report to placement until ctx ends.
func (n *Service) report(ctx context.Context, done chan struct{}) {
	defer close(done)
	n.placement.Reporting(ctx, engine.Descriptor.Name, reportEvery, reporting{n.worker, n.running})
}

// reporting is what the worker tells placement: its room, the requests it is
// running, the deployments it holds and the services it runs instances of. A
// deployment is loaded on its first request without asking placement, and the
// report after it is how placement learns this node holds it.
type reporting struct {
	w        *engine.Service
	services *running
}

func (r reporting) Report() placements.Report {
	out := placements.Report{Room: r.w.Room(), Handling: r.w.Handling()}
	for _, d := range append(r.w.Placements(), r.services.held()...) {
		out.Placements = append(out.Placements, placements.Placement{Resource: d})
	}
	return out
}

var _ placements.Releases = reporting{}

// Release lets go of a stateless service placement's collector found on more nodes
// than its most, this one among those it picked to give it up.
func (r reporting) Release(_ context.Context, resource string) error {
	return r.services.release(resource)
}

// Provisioner is placement as a worker asks it before starting a service's
// instance. *services/placement/client.Client is one.
type Provisioner interface {
	Provision(ctx context.Context, service, resource string) (bool, string, error)
}
