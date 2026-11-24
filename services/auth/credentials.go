package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/linkcreds"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	"github.com/taubyte/tau/pkg/secrets"
	"github.com/taubyte/tau/services/auth/orgs"
)

// credentials.go is a link's credentials: auth keeps them, one sealed record per
// link (linkcreds.Name), and the cloud's own services read them over p2p.

// ErrNoCredentials is a link auth keeps no credentials for.
var ErrNoCredentials = orgs.ErrNoCredentials

// links is where orgs keeps a link's credentials: sealed among auth's secrets. New
// credentials for a link carry the hook secret they replace, for a delivery signed
// just before.
type links struct{ s *secrets.Secrets }

func (l links) Keep(ctx context.Context, project, repository string, hookSecret []byte, deployKey string, at int64) error {
	rec := &authv1.LinkCredentials{HookSecret: hookSecret, DeployKey: deployKey}
	switch old, err := l.Read(ctx, project, repository); {
	case errors.Is(err, ErrNoCredentials):
	case err != nil:
		return err
	case !bytes.Equal(old.GetHookSecret(), hookSecret):
		rec.PreviousHookSecret, rec.ReplacedAt = old.GetHookSecret(), at
	default:
		rec.PreviousHookSecret, rec.ReplacedAt = old.GetPreviousHookSecret(), old.GetReplacedAt()
	}
	raw, err := rec.MarshalVT()
	if err != nil {
		return err
	}
	defer clear(raw)
	return l.s.Set(ctx, linksKey, linkcreds.Name(project, repository), raw)
}

func (l links) Drop(ctx context.Context, project, repository string) error {
	return l.s.Delete(ctx, linkcreds.Name(project, repository))
}

func (l links) Read(ctx context.Context, project, repository string) (*authv1.LinkCredentials, error) {
	raw, err := l.s.Get(ctx, linkcreds.Name(project, repository))
	if errors.Is(err, secrets.ErrNotFound) {
		return nil, fmt.Errorf("%w: %s in %s", ErrNoCredentials, repository, project)
	}
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	rec := new(authv1.LinkCredentials)
	if err := codec.DecodeNonEmpty(raw, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// Links is the links auth keeps, as the cloud's own services reach them: plm finds a
// push's project, a project's repositories and a caller's role on a project, forge
// verifies a push with a link's hook secret and proves the link, and a builder
// clones with its deploy key.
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

// LinksOn is the links as services on h reach them: from the auth node discovery
// names, this one when it runs auth.
func LinksOn(h service.Host) *Links {
	return &Links{reach: service.Reach(h, Protocol, dialLinks)}
}

func dialLinks(h host.Host, id libp2ppeer.ID) (linkClient, error) {
	conn, err := rpc.NewClient(h, id, Protocol)
	if err != nil {
		return linkClient{}, err
	}
	return linkClient{LinkServiceClient: authv1connect.NewLinkServiceClient(conn.HTTP(), conn.URL(), codec.Option()), conn: conn}, nil
}

// Of is one link's credentials; ErrNoCredentials when auth keeps none.
func (c *Links) Of(ctx context.Context, project, repository string) (*authv1.LinkCredentials, error) {
	var out *authv1.LinkCredentials
	err := c.reach.Do(ctx, func(api linkClient) error {
		res, err := api.Credentials(ctx, connect.NewRequest(&authv1.CredentialsRequest{Project: project, Repository: repository}))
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
func (c *Links) Role(ctx context.Context, project, user string) (orgs.Role, error) {
	var out orgs.Role
	err := c.reach.Do(ctx, func(api linkClient) error {
		res, err := api.Role(ctx, connect.NewRequest(&authv1.LinkRoleRequest{Project: project, User: user}))
		if err == nil {
			out = orgs.Role(res.Msg.GetRole())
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
