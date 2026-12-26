package placement

import (
	"context"
	"time"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	heldv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1/heldv1connect"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/services/placement/client"
)

var gcLog = logging.Logger("tau.placement.gc")

// askTimeout bounds one question to a service.
const askTimeout = 5 * time.Second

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
// allows, then releases what a stateless service runs past its most.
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
	srv.trim(ctx, pol)
}

// check is one stale service, asked on its node what it holds: its answer is then
// what placement holds for it, and a node that runs it no more has it forgotten.
// A node that cannot be asked has it forgotten once its service has been silent
// longer than the policy keeps it.
func (srv *server) check(ctx context.Context, h heard, now time.Time, pol policy) error {
	held, err := srv.ask(ctx, h.peer, h.service)
	switch {
	case err == nil:
		return srv.holds(ctx, h.peer, h.service, held, pol)
	case connect.CodeOf(err) == connect.CodeNotFound:
		return srv.store.forget(ctx, h.peer, h.service)
	}
	if now.Sub(h.at) >= pol.gone {
		return srv.store.forget(ctx, h.peer, h.service)
	}
	return nil
}

// holds keeps what a node's service said it holds as its report, with the room,
// load and addresses it last reported.
func (srv *server) holds(ctx context.Context, peer, service string, held []*placementv1.Placement, pol policy) error {
	last, _, err := srv.store.sightOf(ctx, peer, service)
	if err != nil {
		return err
	}
	return srv.store.keep(ctx, report{
		peer: peer, service: service, room: last.room, handling: last.handling,
		addresses: last.addresses, placements: distinct(held),
	}, pol)
}

// trim releases what a stateless service runs on more nodes than its most. Of a
// resource's holders, those advise ranks first keep it and the rest are asked to let
// it go: every node reading the same rows picks the same, so a leader taking over
// mid-sweep asks the same nodes. A stateful resource is never released here, nor one
// not deployed in this region.
func (srv *server) trim(ctx context.Context, pol policy) {
	crowded, err := srv.store.crowded(ctx)
	if err != nil {
		gcLog.Warnf("reading what runs on more than one node: %v", err)
		return
	}
	for _, c := range crowded {
		ok, _, b, err := srv.allowed(ctx, c.resource)
		if err != nil {
			gcLog.Warnf("reading %s's scale: %v", c.resource, err)
			continue
		}
		if !ok || !b.stateless || b.most <= 0 || len(c.holders) <= b.most {
			continue
		}
		for _, peer := range c.holders[b.most:] {
			if err := srv.release(ctx, peer, c.service, c.resource, pol); err != nil {
				gcLog.Warnf("releasing %s's %s on %s: %v", c.service, c.resource, peer, err)
			}
		}
	}
}

// release asks a node's service to let a resource go, and keeps what it holds after.
func (srv *server) release(ctx context.Context, peer, service, resource string, pol policy) error {
	conn, held, err := srv.heldOn(peer)
	if err != nil {
		return err
	}
	defer conn.Close()
	asking, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	res, err := held.Release(asking, connect.NewRequest(&heldv1.ReleaseRequest{Service: service, Resource: resource}))
	if err != nil {
		return err
	}
	return srv.holds(ctx, peer, service, res.Msg.GetPlacements(), pol)
}

// ask is what a node's service holds, asked on the node's HeldProtocol.
func (srv *server) ask(ctx context.Context, peer, service string) ([]*placementv1.Placement, error) {
	conn, held, err := srv.heldOn(peer)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	res, err := held.Placements(ctx, connect.NewRequest(&heldv1.PlacementsRequest{Service: service}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetPlacements(), nil
}

// heldOn is a node's HeldProtocol, over a connection the caller closes.
func (srv *server) heldOn(peer string) (*rpc.Client, heldv1connect.HeldServiceClient, error) {
	id, err := libp2ppeer.Decode(peer)
	if err != nil {
		return nil, nil, err
	}
	conn, err := rpc.NewClient(srv.host, id, client.HeldProtocol)
	if err != nil {
		return nil, nil, err
	}
	return conn, heldv1connect.NewHeldServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
}
