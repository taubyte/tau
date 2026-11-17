package mock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
)

// ErrBadClaim is a claim for no fqdn, or for something that is not a project's id.
var ErrBadClaim = errors.New("mock: a claim needs an fqdn and a project id")

// Claims is every claim the mock was asked for, as "project fqdn", in order.
func (c *CM) Claims() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.claims)
}

// TokenOf is the record a claim of fqdn for project is published with, as the mock
// signs it.
func TokenOf(project, fqdn string) string { return "claim of " + fqdn + " for " + project }

// domains is c answering cm's domain service: a claim of a name for a project, at the
// entry cm names it under.
type domains struct {
	cmv1connect.UnimplementedDomainServiceHandler
	c *CM
}

func (d domains) Claim(_ context.Context, req *connect.Request[cmv1.ClaimRequest]) (*connect.Response[cmv1.DomainClaim], error) {
	fqdn := normal(req.Msg.GetFqdn())
	d.c.mu.Lock()
	defer d.c.mu.Unlock()
	d.c.claims = append(d.c.claims, req.Msg.GetProject()+" "+fqdn)
	if d.c.failing != nil {
		return nil, connect.NewError(connect.CodeUnavailable, d.c.failing)
	}
	id, err := uuid.Parse(req.Msg.GetProject())
	if fqdn == "" || err != nil || id == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrBadClaim)
	}
	sum := sha256.Sum256([]byte(id.String()))
	entry := hex.EncodeToString(sum[:4]) + "." + fqdn
	return connect.NewResponse(&cmv1.DomainClaim{Entry: entry, Type: "txt", Token: TokenOf(id.String(), fqdn)}), nil
}
