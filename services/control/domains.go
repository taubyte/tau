package control

import (
	"context"

	"connectrpc.com/connect"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
)

// domains asks cm for the claim that proves a custom domain is a project's, and for a
// deployment's generated domain.
type domains struct{ *door }

func (d domains) Generated(ctx context.Context, req *connect.Request[controlv1.Scope]) (*connect.Response[controlv1.GeneratedDomain], error) {
	at := req.Msg
	ctx, cancel := d.call(ctx)
	defer cancel()
	if err := d.admit(ctx, req.Header(), toSee, at.GetProject(), at.GetEnvironment()); err != nil {
		return nil, err
	}
	domain, err := d.reach.generated.Get(ctx, &cmv1.DeploymentRef{Project: at.GetProject(), Environment: at.GetEnvironment()})
	if err != nil {
		return nil, forwarded("reading a generated domain", err)
	}
	return connect.NewResponse(&controlv1.GeneratedDomain{Label: domain.GetLabel(), Fqdn: domain.GetFqdn()}), nil
}

func (d domains) Srv(ctx context.Context, req *connect.Request[controlv1.ProxyRef]) (*connect.Response[controlv1.SrvName], error) {
	at := req.Msg
	ctx, cancel := d.call(ctx)
	defer cancel()
	if err := d.admit(ctx, req.Header(), toSee, at.GetProject(), at.GetEnvironment()); err != nil {
		return nil, err
	}
	name, err := d.reach.srv.Get(ctx, &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: at.GetProject(), Environment: at.GetEnvironment()}, Resource: at.GetProxy()})
	if err != nil {
		return nil, forwarded("reading a proxy's SRV name", err)
	}
	return connect.NewResponse(&controlv1.SrvName{Id: name.GetId(), Fqdn: name.GetFqdn()}), nil
}

func (d domains) Claim(ctx context.Context, req *connect.Request[controlv1.ClaimRequest]) (*connect.Response[controlv1.DomainClaim], error) {
	at := req.Msg
	ctx, cancel := d.call(ctx)
	defer cancel()
	if err := d.admit(ctx, req.Header(), toClaimDomain, at.GetProject(), at.GetFqdn()); err != nil {
		return nil, err
	}
	claim, err := d.reach.domains.Claim(ctx, at.GetProject(), at.GetFqdn())
	if err != nil {
		return nil, forwarded("claiming a domain", err)
	}
	return connect.NewResponse(&controlv1.DomainClaim{Entry: claim.GetEntry(), Type: claim.GetType(), Token: claim.GetToken()}), nil
}
