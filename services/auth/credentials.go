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
	statsService "github.com/taubyte/tau/services/stats"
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

// Report says how many of auth's secrets are sealed under the genesis ring.
func (s *Service) Report(snap *statsService.Snapshot) {
	if s.secrets != nil {
		snap.Transient(Descriptor.Name, s.secrets.Transient())
	}
}

// LinkCredentials is links' credentials as the cloud's own services read them from
// auth: plm checks a push against its webhook's secret, a builder clones with its
// deploy key.
type LinkCredentials struct {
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

// LinkCredentialsOn is links' credentials as services on h reach them: from the auth
// beside them, else from an auth node discovery names.
func LinkCredentialsOn(h service.Host) *LinkCredentials {
	return &LinkCredentials{reach: service.ReachAs(h, Protocol, func(s *Service) linkClient { return linkClient{LinkServiceClient: s.orgServer.Links()} }, dialLinks)}
}

func dialLinks(h host.Host, id libp2ppeer.ID) (linkClient, error) {
	conn, err := rpc.NewClient(h, id, Protocol)
	if err != nil {
		return linkClient{}, err
	}
	return linkClient{LinkServiceClient: authv1connect.NewLinkServiceClient(conn.HTTP(), conn.URL(), codec.Option()), conn: conn}, nil
}

// Of is one link's credentials; ErrNoCredentials when auth keeps none.
func (c *LinkCredentials) Of(ctx context.Context, project, repository string) (*authv1.LinkCredentials, error) {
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

// Close releases the stream to the auth node dialled.
func (c *LinkCredentials) Close() error { return c.reach.Close() }
