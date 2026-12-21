package client

import (
	"context"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// Identity asks one auth node who a caller is, against its IdentityService.
type Identity struct {
	conn *rpc.Client
	svc  authv1connect.IdentityServiceClient
}

// NewIdentity dials the auth node at.
func NewIdentity(h host.Host, at libp2ppeer.ID) (*Identity, error) {
	conn, err := rpc.NewClient(h, at, Protocol)
	if err != nil {
		return nil, err
	}
	return &Identity{conn: conn, svc: authv1connect.NewIdentityServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

// Caller is the id of the user a tau token was issued to. A token auth refuses is
// its Unauthenticated error.
func (c *Identity) Caller(ctx context.Context, token string) (string, error) {
	resp, err := c.svc.Verify(ctx, connect.NewRequest(&authv1.VerifyRequest{Token: token}))
	if err != nil {
		return "", err
	}
	return resp.Msg.GetUser().GetId(), nil
}

func (c *Identity) Close() { c.conn.Close() }

// Identities is who callers are, asked of the auth node discovery names, this one when
// it runs auth.
type Identities struct {
	reach *rpc.Reacher[*Identity]
}

// IdentitiesOn is the identities as services on h reach them.
func IdentitiesOn(h service.Host) *Identities {
	return &Identities{reach: service.Reach(h, Protocol, NewIdentity)}
}

// Caller is who the auth node reached says token was issued to.
func (c *Identities) Caller(ctx context.Context, token string) (user string, err error) {
	err = c.reach.Do(ctx, func(id *Identity) error {
		user, err = id.Caller(ctx, token)
		return err
	})
	return user, err
}

// Close releases the stream to the auth node dialled.
func (c *Identities) Close() error { return c.reach.Close() }
