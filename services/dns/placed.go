package dns

import (
	"context"

	"github.com/taubyte/tau/pkg/invoke"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

// placedWorkers is the workers as this dns server reaches a zone's resolver: it asks
// placement which workers are placed for it, through its placement client, which
// keeps the answer until placement says it changed, and asks those workers in that
// order. Placement naming nobody, or out of reach, fails the lookup at once.
type placedWorkers struct {
	placement *placements.Client
	workers   *worker.Client
}

func (p placedWorkers) Lookup(ctx context.Context, at worker.Callee, q invoke.Question) (*invoke.Resolution, error) {
	ids, err := p.placement.Workers(ctx, at.Handle, at.Project, at.Environment)
	if err != nil {
		return nil, err
	}
	return p.workers.Lookup(ctx, worker.Placed{Address: at.Address, Workers: ids}, q)
}
