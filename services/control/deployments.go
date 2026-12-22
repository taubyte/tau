package control

import (
	"context"

	"connectrpc.com/connect"

	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
)

// deployments reads what a project's environments run from manifests.
type deployments struct{ *door }

func (d deployments) List(ctx context.Context, req *connect.Request[controlv1.ProjectRequest]) (*connect.Response[controlv1.Environments], error) {
	project := req.Msg.GetProject()
	ctx, cancel := d.call(ctx)
	defer cancel()
	if err := d.admit(ctx, req.Header(), toSee, project); err != nil {
		return nil, err
	}
	environments, err := d.reach.table.Environments(ctx, project)
	if err != nil {
		return nil, forwarded("listing deployments", err)
	}
	return connect.NewResponse(&controlv1.Environments{Environments: environments}), nil
}

func (d deployments) Get(ctx context.Context, req *connect.Request[controlv1.Scope]) (*connect.Response[controlv1.Deployment], error) {
	at := req.Msg
	ctx, cancel := d.call(ctx)
	defer cancel()
	if err := d.admit(ctx, req.Header(), toSee, at.GetProject(), at.GetEnvironment()); err != nil {
		return nil, err
	}
	pointer, err := d.reach.table.Resolve(ctx, at.GetProject(), at.GetEnvironment())
	if err != nil {
		return nil, forwarded("resolving a deployment", err)
	}
	compiled, err := d.reach.table.Object(ctx, pointer.Object)
	if err != nil {
		return nil, forwarded("reading a deployment", err)
	}
	return connect.NewResponse(&controlv1.Deployment{Compiled: compiled}), nil
}
