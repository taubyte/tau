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

// claim is Claim asked of each cm node found until one answers it, waiting for a cm
// node to reach as untilReached does.
func (d *Domains) claim(ctx context.Context, project, fqdn string) (*cmv1.DomainClaim, error) {
	var claim *cmv1.DomainClaim
	err := untilReached(ctx, d.node, func() (bool, error) {
		targets := found(d.node)
		if len(targets) == 0 {
			return false, ErrNoPeers
		}
		var (
			errs    []error
			reached bool
		)
		for _, p := range targets {
			svc, err := d.at(p)
			if err == nil {
				var res *connect.Response[cmv1.DomainClaim]
				if res, err = svc.Claim(ctx, connect.NewRequest(&cmv1.ClaimRequest{Fqdn: fqdn, Project: project})); err == nil {
					claim = res.Msg
					return true, nil
				}
				if connect.CodeOf(err) == connect.CodeInvalidArgument {
					return true, ErrBadClaim
				}
			}
			reached = reached || !rpc.Unreached(err)
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
		}
		return reached, errors.Join(errs...)
	})
	return claim, err
}

// Prove is nil when fqdn is proven to be project's, as the first cm node
// that answers says.
func (d *Domains) Prove(ctx context.Context, project, fqdn string) error {
	return untilReached(ctx, d.node, func() (bool, error) {
		targets := found(d.node)
		if len(targets) == 0 {
			return false, fmt.Errorf("%w: %s: %w", ErrUnproven, fqdn, ErrNoPeers)
		}
		var (
			errs    []error
			reached bool
		)
		for _, p := range targets {
			svc, err := d.at(p)
			if err == nil {
				if _, err = svc.Prove(ctx, connect.NewRequest(&cmv1.ClaimRequest{Fqdn: fqdn, Project: project})); err == nil {
					return true, nil
				}
				var refused *connect.Error
				if errors.As(err, &refused) && refused.Code() == connect.CodeFailedPrecondition {
					return true, fmt.Errorf("%w%s", ErrUnproven, strings.TrimPrefix(refused.Message(), ErrUnproven.Error()))
				}
			}
			if errors.Is(err, ErrUnproven) {
				return true, err
			}
			reached = reached || !rpc.Unreached(err)
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
		}
		return reached, fmt.Errorf("%w: %s: %w", ErrUnproven, fqdn, errors.Join(errs...))
	})
}
