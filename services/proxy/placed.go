package proxy

import (
	"context"
	"net"

	"github.com/taubyte/tau/pkg/invoke"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

// placedWorkers is the workers as this proxy reaches them: it asks placement which
// workers are placed for a workload, through its placement client, which keeps the
// answer until placement says it changed, and calls those workers in that order.
// Placement naming nobody, or out of reach, fails the call at once.
type placedWorkers struct {
	placement *placements.Client
	workers   *worker.Client
}

var _ Workers = placedWorkers{}

func (p placedWorkers) to(ctx context.Context, at worker.Callee) (worker.Placed, error) {
	ids, err := p.placement.Workers(ctx, at.Handle, at.Project, at.Environment)
	return worker.Placed{Address: at.Address, Workers: ids}, err
}

func (p placedWorkers) Conn(ctx context.Context, at worker.Callee, port string) (net.Conn, error) {
	to, err := p.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.workers.Conn(ctx, to, port)
}

func (p placedWorkers) Direct(ctx context.Context, at worker.Callee, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	to, err := p.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.workers.Direct(ctx, to, conn, peeked)
}

func (p placedWorkers) Authorize(ctx context.Context, at worker.Callee, conn *invoke.Connection) (*invoke.Verdict, error) {
	to, err := p.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.workers.Authorize(ctx, to, conn)
}
