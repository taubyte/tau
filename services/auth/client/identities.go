package client

import (
	"context"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// Remote is one auth node, asked who a caller is against its IdentityService.
type Remote struct {
	conn *rpc.Client
	svc  authv1connect.IdentityServiceClient
}

// identityDialer dials auth's identities.
type identityDialer struct{}

func (identityDialer) Dial(h host.Host, at libp2ppeer.ID) (*Remote, error) {
	conn, err := rpc.NewClient(h, at, Protocol)
	if err != nil {
		return nil, err
	}
	return &Remote{conn: conn, svc: authv1connect.NewIdentityServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

// Caller is the id of the user a tau token was issued to. A token auth refuses is
// its Unauthenticated error.
func (c *Remote) Caller(ctx context.Context, token string) (string, error) {
	resp, err := c.svc.Verify(ctx, connect.NewRequest(&authv1.VerifyRequest{Token: token}))
	if err != nil {
		return "", err
	}
	return resp.Msg.GetUser().GetId(), nil
}

func (c *Remote) Close() { c.conn.Close() }

// Identities is who callers are, asked of the auth node discovery names, this one when
// it runs auth.
type Identities struct {
	reach *rpc.Reacher[*Remote]
}

// Caller is who the auth node reached says token was issued to.
func (c *Identities) Caller(ctx context.Context, token string) (user string, err error) {
	err = c.reach.Repeat(ctx, rpc.Reads{}, func(ctx context.Context, id *Remote) error {
		user, err = id.Caller(ctx, token)
		return err
	})
	return user, err
}

// Close releases the stream to the auth node dialled.
func (c *Identities) Close() error { return c.reach.Close() }
