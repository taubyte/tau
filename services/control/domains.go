package control

import (
	"context"

	"connectrpc.com/connect"

	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
)

// domains asks cm for the claim that proves a custom domain is a project's.
type domains struct{ *door }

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
