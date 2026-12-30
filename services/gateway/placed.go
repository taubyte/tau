package gateway

import (
	"context"
	"net"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

// placedWorkers is the workers as this gateway reaches them: it asks placement which
// workers are placed for a resource, through its placement client, which keeps the
// answer until placement says it changed, and calls those workers in that order.
// Placement naming nobody, or out of reach, fails the call at once.
type placedWorkers struct {
	placement *placements.Client
	workers   *worker.Client
}

var (
	_ Workers = placedWorkers{}
	_ Admits  = placedWorkers{}
)

func (p placedWorkers) to(ctx context.Context, at worker.Callee) (worker.Placed, error) {
	ids, err := p.placement.Workers(ctx, at.Handle, at.Project, at.Environment)
	return worker.Placed{Address: at.Address, Workers: ids}, err
}

func (p placedWorkers) Invoke(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Response, error) {
	to, err := p.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.workers.Invoke(ctx, to, req)
}

func (p placedWorkers) Transform(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Outcome, error) {
	to, err := p.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.workers.Transform(ctx, to, req)
}

func (p placedWorkers) Route(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Routing, error) {
	to, err := p.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.workers.Route(ctx, to, req)
}

func (p placedWorkers) Conn(ctx context.Context, at worker.Callee, port string) (net.Conn, error) {
	to, err := p.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.workers.Conn(ctx, to, port)
}

func (p placedWorkers) Files(ctx context.Context, at worker.Callee, serving site.Serving, method, path string) (*invoke.Response, error) {
	to, err := p.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.workers.Files(ctx, to, serving, method, path)
}

func (p placedWorkers) AdmitRequest(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Admission, error) {
	to, err := p.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.workers.AdmitRequest(ctx, to, req)
}

// AdmitInstance asks the workers placed for the deployment of the bus at handle.
func (p placedWorkers) AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error {
	project, environment, _ := specs.SplitHandle(handle)
	to, err := p.to(ctx, worker.Callee{Address: specs.Address{Project: project, Environment: environment}})
	if err != nil {
		return err
	}
	return p.workers.AdmitInstance(ctx, to, handle, settings, instance)
}
