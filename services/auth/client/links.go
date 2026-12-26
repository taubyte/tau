package client

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// Links is the links auth keeps, as the cloud's own services reach them: plm finds a
// push's project, a project's repositories and a caller's role on a project, forge
// verifies a push with a link's hook secret and proves the link with its deploy key,
// and a builder clones with the deploy key.
type Links struct {
	reach *rpc.Reacher[linkClient]
}

// linkClient is auth's LinkService, and what closes the stream to it.
type linkClient struct {
	authv1connect.LinkServiceClient
	conn *rpc.Client
}

func (c linkClient) Close() {
	if c.conn != nil {
		c.conn.Close()
	}
}

// linkDialer dials auth's links.
type linkDialer struct{}

func (linkDialer) Dial(h host.Host, id libp2ppeer.ID) (linkClient, error) {
	conn, err := rpc.NewClient(h, id, Protocol)
	if err != nil {
		return linkClient{}, err
	}
	return linkClient{LinkServiceClient: authv1connect.NewLinkServiceClient(conn.HTTP(), conn.URL(), codec.Option()), conn: conn}, nil
}

// HookSecret is one link's webhook secret, with the one it replaced;
// ErrNoCredentials when auth keeps none.
func (c *Links) HookSecret(ctx context.Context, project, repository string) (*authv1.LinkHookSecret, error) {
	var out *authv1.LinkHookSecret
	err := c.reach.Do(ctx, func(api linkClient) error {
		res, err := api.HookSecret(ctx, connect.NewRequest(&authv1.CredentialsRequest{Project: project, Repository: repository}))
		if err == nil {
			out = res.Msg
		}
		return err
	})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, errors.Join(ErrNoCredentials, err)
	}
	return out, err
}

// DeployKey is one link's deploy key, the private half; ErrNoCredentials when auth
// keeps none.
func (c *Links) DeployKey(ctx context.Context, project, repository string) (string, error) {
	var out string
	err := c.reach.Do(ctx, func(api linkClient) error {
		res, err := api.DeployKey(ctx, connect.NewRequest(&authv1.CredentialsRequest{Project: project, Repository: repository}))
		if err == nil {
			out = res.Msg.GetKey()
		}
		return err
	})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return "", errors.Join(ErrNoCredentials, err)
	}
	return out, err
}

// Linked is the links of a project, of a repository, or every one when neither is
// named: a project's main repository first.
func (c *Links) Linked(ctx context.Context, project, repository string) ([]*authv1.RepositoryLink, error) {
	var out []*authv1.RepositoryLink
	err := c.reach.Do(ctx, func(api linkClient) error {
		res, err := api.Links(ctx, connect.NewRequest(&authv1.LinksRequest{Project: project, Repository: repository}))
		if err == nil {
			out = res.Msg.GetLinks()
		}
		return err
	})
	return out, err
}

// Role is user's role on a project; a connect NotFound when they hold none.
func (c *Links) Role(ctx context.Context, project, user string) (Role, error) {
	var out Role
	err := c.reach.Do(ctx, func(api linkClient) error {
		res, err := api.Role(ctx, connect.NewRequest(&authv1.LinkRoleRequest{Project: project, User: user}))
		if err == nil {
			out = Role(res.Msg.GetRole())
		}
		return err
	})
	return out, err
}

// Named is a project's name and its org's; a connect NotFound for a project there
// is none of.
func (c *Links) Named(ctx context.Context, project string) (org, name string, err error) {
	err = c.reach.Do(ctx, func(api linkClient) error {
		res, err := api.Named(ctx, connect.NewRequest(&authv1.NamedRequest{Project: project}))
		if err == nil {
			org, name = res.Msg.GetOrg(), res.Msg.GetProject()
		}
		return err
	})
	return org, name, err
}

// Prove marks a link proven, forge's write once it has seen the repository's hook
// sign a delivery and read the repository with its deploy key.
func (c *Links) Prove(ctx context.Context, project, repository string) error {
	return c.reach.Do(ctx, func(api linkClient) error {
		_, err := api.Prove(ctx, connect.NewRequest(&authv1.ProveLinkRequest{Project: project, Repository: repository}))
		return err
	})
}

// KeyRead records what forge found reading a link's repository with its deploy key:
// refused, or read.
func (c *Links) KeyRead(ctx context.Context, project, repository string, refused bool) error {
	return c.reach.Do(ctx, func(api linkClient) error {
		_, err := api.KeyRead(ctx, connect.NewRequest(&authv1.KeyReadRequest{Project: project, Repository: repository, Refused: refused}))
		return err
	})
}

// Close releases the stream to the auth node dialled.
func (c *Links) Close() error { return c.reach.Close() }
