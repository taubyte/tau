package client

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
)

// ErrBadClaim is a claim asked for something that cannot be claimed.
var ErrBadClaim = errors.New("cm: a claim needs an fqdn and a project id")

// Domains issues claims and proves them, against whichever cm nodes answer.
type Domains struct {
	host   host.Host
	locate Locator

	mu    sync.Mutex
	conns map[peer.ID]*rpc.Client
}

// NewDomains builds the domain client over the cm at finds, asked at call time.
func NewDomains(h host.Host, at Locator) (*Domains, error) {
	if h == nil {
		return nil, ErrNoHost
	}
	return &Domains{host: h, locate: at, conns: map[peer.ID]*rpc.Client{}}, nil
}

// Close releases every stream.
func (d *Domains) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, conn := range d.conns {
		conn.Close()
		delete(d.conns, id)
	}
	return nil
}

func (d *Domains) at(p peer.ID) (cmv1connect.DomainServiceClient, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	conn, ok := d.conns[p]
	if !ok {
		var err error
		if conn, err = rpc.NewClient(d.host, p, Protocol); err != nil {
			return nil, err
		}
		d.conns[p] = conn
	}
	return cmv1connect.NewDomainServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
}

// Claim is the TXT record that proves fqdn is project's.
func (d *Domains) Claim(ctx context.Context, project, fqdn string) (*cmv1.DomainClaim, error) {
	targets := d.locate.Peers()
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
	targets := d.locate.Peers()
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
