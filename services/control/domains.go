package control

import (
	"context"

	"connectrpc.com/connect"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
)

// domains asks cm for the claim that proves a custom domain is a project's, and for
// what cm gave a deployment: its generated domain, its proxies' SRV names and the
// certificates it is served with.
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

// Certificate is read only for a name of the deployment's: the project's
// certificate covering it, or the cloud's for a name under the deployment's
// generated domain. Any other is not found, as a name with none is.
func (d domains) Certificate(ctx context.Context, req *connect.Request[controlv1.CertificateRef]) (*connect.Response[controlv1.KeptCertificate], error) {
	at := req.Msg
	ctx, cancel := d.call(ctx)
	defer cancel()
	if err := d.admit(ctx, req.Header(), toSee, at.GetProject(), at.GetEnvironment(), at.GetName()); err != nil {
		return nil, err
	}
	name := cm.Normal(at.GetName())
	proj, err := d.deployment(ctx, at.GetProject(), at.GetEnvironment())
	if err != nil {
		return nil, err
	}
	if c, id, ok := proj.CertificateFor(name); ok {
		issued, err := d.reach.kept.Held(ctx, &cmv1.CertificateRef{Project: at.GetProject(), Id: id}, c.Source == specs.CertificateSourceProvided)
		if err != nil {
			return nil, forwarded("reading a certificate", err)
		}
		return connect.NewResponse(keptOf(issued)), nil
	}
	domain, err := d.reach.generated.Get(ctx, &cmv1.DeploymentRef{Project: at.GetProject(), Environment: at.GetEnvironment()})
	if err != nil {
		return nil, forwarded("reading a generated domain", err)
	}
	if !cm.Under(domain.GetFqdn(), name) {
		return nil, denied()
	}
	issued, err := d.reach.kept.Certificate(ctx, name)
	if err != nil {
		return nil, forwarded("reading a certificate", err)
	}
	return connect.NewResponse(keptOf(issued)), nil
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
