package client

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/protocolcache"
)

// ErrNonePlaced is placement naming no worker for a workload: nothing runs it, and
// nothing is to be asked to.
var ErrNonePlaced = errors.New("placement: no worker is placed to take this")

// Workers is the workers placement names for a workload, in the order a caller asks
// them: those holding an instance of it (handle) first, since a hot one starts
// nothing; then those it advises for its deployment, since a warm node with less room
// is still the better choice than a cold one with more. Each is named once. With no
// handle only the deployment's are. A placement that cannot be reached is
// ErrUnreachable, one that cannot answer is its error, and one that names nobody is
// ErrNonePlaced: each at once, since a caller answers its own caller with it.
func (c *Client) Workers(ctx context.Context, handle, project, environment string) ([]peer.ID, error) {
	var out []peer.ID
	if handle != "" {
		instances, err := c.Advise(ctx, service.Worker, handle)
		if err != nil {
			return nil, unreachable(err)
		}
		for _, cand := range instances {
			if cand.Holds && !slices.Contains(out, cand.Peer) {
				out = append(out, cand.Peer)
			}
		}
	}
	advice, err := c.Advise(ctx, service.Worker, Deployment(project, environment))
	if err != nil {
		return nil, unreachable(err)
	}
	for _, cand := range advice {
		if !slices.Contains(out, cand.Peer) {
			out = append(out, cand.Peer)
		}
	}
	if len(out) == 0 {
		return nil, ErrNonePlaced
	}
	return out, nil
}

// unreachable is err said as ErrUnreachable when no placement node could be reached
// to ask.
func unreachable(err error) error {
	if !errors.Is(err, ErrUnreachable) && (errors.Is(err, protocolcache.ErrUnreached) || rpc.Unreached(err)) {
		return fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	return err
}
