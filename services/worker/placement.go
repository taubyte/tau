package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// reportEvery is how often the worker reports itself to placement (D20), and
// askFor how long it waits for placement's permission before going ahead without
// it: no request waits on placement.
const (
	reportEvery = 10 * time.Second
	askFor      = 2 * time.Second
)

// ErrRefused is a deployment or a service placement refused this node a new
// instance of (D23, D27): the request goes to the next node it advises.
var ErrRefused = errors.New("worker: placement refused this node a new instance")

// report runs the worker's report to placement until ctx ends.
func (n *Service) report(ctx context.Context, done chan struct{}) {
	defer close(done)
	n.placement.Reporting(ctx, engine.Descriptor.Name, reportEvery, reporting{n.worker, n.running})
}

// reporting is what the worker tells placement: its room, the requests it is
// running, the deployments it holds and the services it runs instances of.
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

// Provisioner is placement as a worker asks it before starting an instance.
// *services/placement/client.Client is one.
type Provisioner interface {
	Provision(ctx context.Context, service, resource string) (bool, string, error)
}

// provisioning is the manifests the worker reads its projects through, asking
// placement's permission before it loads a project it does not hold: the moment it
// starts serving a deployment (D19). The project cache loads an object only when
// it holds none, so a Resolve notes whose object it is, and the Object after it
// asks. A placement that cannot be asked does not hold a request up.
type provisioning struct {
	engine.Manifests
	placement Provisioner

	mu sync.Mutex
	of map[manifests.ObjectID]manifests.Deployment
}

func newProvisioning(source engine.Manifests, p Provisioner) *provisioning {
	return &provisioning{Manifests: source, placement: p, of: map[manifests.ObjectID]manifests.Deployment{}}
}

func (p *provisioning) Resolve(ctx context.Context, project, environment string) (manifests.Pointer, error) {
	ptr, err := p.Manifests.Resolve(ctx, project, environment)
	if err == nil {
		p.mu.Lock()
		p.of[ptr.Object] = manifests.Deployment{Project: project, Environment: environment}
		p.mu.Unlock()
	}
	return ptr, err
}

func (p *provisioning) Object(ctx context.Context, id manifests.ObjectID) ([]byte, error) {
	p.mu.Lock()
	d, ok := p.of[id]
	delete(p.of, id)
	p.mu.Unlock()
	if ok {
		asking, cancel := context.WithTimeout(ctx, askFor)
		allowed, reason, err := p.placement.Provision(asking, engine.Descriptor.Name, placements.Deployment(d.Project, d.Environment))
		cancel()
		if err == nil && !allowed {
			return nil, fmt.Errorf("%w: %s/%s: %s", ErrRefused, d.Project, d.Environment, reason)
		}
	}
	return p.Manifests.Object(ctx, id)
}
