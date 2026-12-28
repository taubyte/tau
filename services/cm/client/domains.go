package client

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
)

// ErrBadClaim is a claim asked for something that cannot be claimed.
var ErrBadClaim = errors.New("cm: a claim needs an fqdn and a project id")

// Domains issues claims and proves them, against whichever cm nodes answer.
type Domains struct{ *conns }

func (d *Domains) at(p peer.ID) (cmv1connect.DomainServiceClient, error) {
	conn, err := d.to(p)
	if err != nil {
		return nil, err
	}
	return cmv1connect.NewDomainServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
}

// Claim is the TXT record that proves fqdn is project's, asked again as a read is.
func (d *Domains) Claim(ctx context.Context, project, fqdn string) (*cmv1.DomainClaim, error) {
	var out *cmv1.DomainClaim
	err := rpc.RetryOf(d.node).Repeat(ctx, rpc.Reads{}, func(ctx context.Context) error {
		var err error
		out, err = d.claim(ctx, project, fqdn)
		return err
	})
	return out, err
}

// claim is Claim asked of each cm node found until one answers it.
func (d *Domains) claim(ctx context.Context, project, fqdn string) (*cmv1.DomainClaim, error) {
	targets := found(d.node)
	if len(targets) == 0 {
		return nil, ErrNoPeers
	}
	var errs []error
	for _, p := range targets {
		svc, err := d.at(p)
		if err == nil {
			var res *connect.Response[cmv1.DomainClaim]
			if res, err = svc.Claim(ctx, connect.NewRequest(&cmv1.ClaimRequest{Fqdn: fqdn, Project: project})); err == nil {
				return res.Msg, nil
			}
			if connect.CodeOf(err) == connect.CodeInvalidArgument {
				return nil, ErrBadClaim
			}
		}
		errs = append(errs, fmt.Errorf("%s: %w", p, err))
	}
	return nil, errors.Join(errs...)
}

// Prove is nil when fqdn is proven to be project's, as the first cm node
// that answers says.
func (d *Domains) Prove(ctx context.Context, project, fqdn string) error {
	targets := found(d.node)
	if len(targets) == 0 {
		return fmt.Errorf("%w: %s: %w", ErrUnproven, fqdn, ErrNoPeers)
	}
	var errs []error
	for _, p := range targets {
		svc, err := d.at(p)
		if err == nil {
			if _, err = svc.Prove(ctx, connect.NewRequest(&cmv1.ClaimRequest{Fqdn: fqdn, Project: project})); err == nil {
				return nil
			}
			var refused *connect.Error
			if errors.As(err, &refused) && refused.Code() == connect.CodeFailedPrecondition {
				return fmt.Errorf("%w%s", ErrUnproven, strings.TrimPrefix(refused.Message(), ErrUnproven.Error()))
			}
		}
		if errors.Is(err, ErrUnproven) {
			return err
		}
		errs = append(errs, fmt.Errorf("%s: %w", p, err))
	}
	return fmt.Errorf("%w: %s: %w", ErrUnproven, fqdn, errors.Join(errs...))
}
