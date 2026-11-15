package placement

import (
	"context"
	"time"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
	"github.com/taubyte/tau/pkg/stats"
)

var gcLog = logging.Logger("tau.placement.gc")

// askTimeout bounds one question to a service.
const askTimeout = 5 * time.Second

// Stats is the stats service beside placement: since when it last heard each node.
type Stats interface {
	All() []stats.Node
}

// collect runs the garbage collector on whichever node leads placement's database:
// raft decides who runs it.
func (srv *server) collect(every time.Duration) {
	defer srv.wg.Done()
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-srv.ctx.Done():
			return
		case <-tick.C:
		}
		if srv.db.Group().IsLeader() {
			srv.sweep(srv.ctx)
		}
	}
}

// sweep checks on every service that has not reported for longer than the policy
// allows.
func (srv *server) sweep(ctx context.Context) {
	pol := srv.policy(ctx)
	now := srv.store.now()
	stale, err := srv.store.staleSince(ctx, now.Add(-pol.stale))
	if err != nil {
		gcLog.Warnf("reading what is stale: %v", err)
		return
	}
	for _, h := range stale {
		if err := srv.check(ctx, h, now, pol); err != nil {
			gcLog.Warnf("checking %s on %s: %v", h.service, h.peer, err)
		}
	}
}

// check is one stale service, asked on its node what it holds: its answer is then
// what placement holds for it, and a node that runs it no more has it forgotten.
// A node that cannot be asked has it forgotten once it has been gone longer than
// the policy keeps it, as stats tells.
func (srv *server) check(ctx context.Context, h heard, now time.Time, pol policy) error {
	held, err := srv.ask(ctx, h.peer, h.service)
	switch {
	case err == nil:
		last, _, err := srv.store.sightOf(ctx, h.peer, h.service)
		if err != nil {
			return err
		}
		return srv.store.keep(ctx, report{
			peer: h.peer, service: h.service, room: last.room, handling: last.handling,
			addresses: last.addresses, placements: distinct(held),
		}, pol)
	case connect.CodeOf(err) == connect.CodeNotFound:
		return srv.store.forget(ctx, h.peer, h.service)
	}
	if srv.goneFor(h, now) >= pol.gone {
		return srv.store.forget(ctx, h.peer, h.service)
	}
	return nil
}

// goneFor is how long a node has not been heard from: since its service last
// reported, or since stats last heard the node when that is later.
func (srv *server) goneFor(h heard, now time.Time) time.Duration {
	gone := now.Sub(h.at)
	if srv.stats == nil {
		return gone
	}
	for _, n := range srv.stats.All() {
		if n.Peer == h.peer && n.Age < gone {
			return n.Age
		}
	}
	return gone
}

// ask is what a node's service holds, asked on the node's HeldProtocol.
func (srv *server) ask(ctx context.Context, peer, service string) ([]*placementv1.Placement, error) {
	id, err := libp2ppeer.Decode(peer)
	if err != nil {
		return nil, err
	}
	conn, err := rpc.NewClient(srv.host, id, HeldProtocol)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	res, err := placementv1connect.NewHeldServiceClient(conn.HTTP(), conn.URL(), codec.Option()).Placements(ctx, connect.NewRequest(&placementv1.PlacementsRequest{Service: service}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetPlacements(), nil
}
