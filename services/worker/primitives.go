package worker

import (
	"context"
	"errors"

	primitivesService "github.com/taubyte/tau/services/primitives/client"
	"github.com/taubyte/tau/services/worker/primitive"
)

// How everything here reaches the primitives service: guest sends and appends, and the
// dispatcher's claims. The adapter is services/worker/primitive.
//
// It is the local service or a node in the fleet, never a local fallback: a queue
// answered either way would be two queues that cannot see each other. Which node is
// asked per call of the finder. A routed node may be a follower that
// refuses the write; the caller retries.

// ErrNoPrimitives is a worker that needs the `sync` kind and has nothing to reach
// it through.
var ErrNoPrimitives = errors.New("worker: no primitives service is reachable")

// openPrimitivesReach wires the send reach into the primitives service.
func (n *Service) openPrimitivesReach() {
	n.sends = primitivesService.New(n.host.Peer())
}

// reachedPrimitives is the primitives service as the worker's seam reaches it.
type reachedPrimitives struct{ *primitivesService.Client }

func (r reachedPrimitives) Now(ctx context.Context) (primitive.Seam, error) {
	remote, err := r.Client.Now(ctx)
	if err != nil {
		return nil, err
	}
	return remote, nil
}

// syncBacking is this node's one reach into the primitives service, built during
// construction only: once Start spawns the dispatcher the field is read concurrently.
func (n *Service) syncBacking() (*primitive.Backing, error) {
	if n.syncs == nil {
		backing, err := primitive.New(reachedPrimitives{n.sends})
		if err != nil {
			return nil, err
		}
		n.syncs = backing
	}
	return n.syncs, nil
}
