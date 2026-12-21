package placement

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/services/placement/client"
)

// forHeader names the node a report is from, when a placement node passes it on to
// the node leading placement's database. Passed on again, it would be chasing
// leadership round the group; it is refused instead, to be sent again.
const forHeader = "Tau-Placement-For"

// maxResources bounds one Advise.
const maxResources = 256

var (
	errMoving   = errors.New("placement: the leadership of placement's database is moving")
	errNoLeader = errors.New("placement: placement's database has no leader to write it")
)

type handler struct{ srv *server }

var _ placementv1connect.PlacementServiceHandler = handler{}

// from is the node a call speaks for: the one a placement node passed it on for,
// the peer it came from, or this one for a call made in this process.
func (srv *server) from(ctx context.Context, h http.Header) (libp2ppeer.ID, error) {
	if v := h.Get(forHeader); v != "" {
		return libp2ppeer.Decode(v)
	}
	if id, err := rpc.RemotePeer(ctx); err == nil {
		return id, nil
	}
	return srv.host.ID(), nil
}

// leader is a connection to the placement node leading placement's database, when
// that is another; nil when this node leads.
func (srv *server) leader(h http.Header) (*rpc.Client, error) {
	group := srv.db.Group()
	if group.IsLeader() {
		return nil, nil
	}
	if h.Get(forHeader) != "" {
		return nil, connect.NewError(connect.CodeUnavailable, errMoving)
	}
	id, err := group.Leader()
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.Join(errNoLeader, err))
	}
	conn, err := rpc.NewClient(srv.host, id, client.Protocol)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return conn, nil
}

// Update is a service's report, kept by the collector on the node leading
// placement's database.
func (h handler) Update(ctx context.Context, req *connect.Request[placementv1.UpdateRequest]) (*connect.Response[placementv1.UpdateResponse], error) {
	if err := h.srv.closing(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	r := req.Msg
	if r.GetService() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("placement: a report names its service"))
	}
	if room := r.GetRoom(); math.IsNaN(room) || room < 0 || room > 1 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("placement: room is between 0 and 1"))
	}
	from, err := h.srv.from(ctx, req.Header())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	conn, err := h.srv.leader(req.Header())
	if err != nil {
		return nil, err
	}
	if conn != nil {
		defer conn.Close()
		out := connect.NewRequest(r)
		out.Header().Set(forHeader, from.String())
		return placementv1connect.NewPlacementServiceClient(conn.HTTP(), conn.URL(), codec.Option()).Update(ctx, out)
	}
	if err := h.srv.store.keep(ctx, report{
		peer: from.String(), service: r.GetService(), room: r.GetRoom(), handling: r.GetHandling(),
		addresses: r.GetAddresses(), placements: distinct(r.GetPlacements()),
	}, h.srv.policy(ctx)); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return connect.NewResponse(&placementv1.UpdateResponse{}), nil
}

// Advise is query: for each resource, the nodes that can serve it. Sent with a
// session and an entry, the answer is bound to what it was read from; one naming a
// resource not deployed here is not, since deploying it changes nothing placement
// holds.
func (h handler) Advise(ctx context.Context, req *connect.Request[placementv1.AdviseRequest]) (*connect.Response[placementv1.AdviseResponse], error) {
	if err := h.srv.closing(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	service, resources := req.Msg.GetService(), req.Msg.GetResources()
	if service == "" || len(resources) == 0 || len(resources) > maxResources {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("placement: advice names a service and between 1 and 256 resources"))
	}
	pol := h.srv.policy(ctx)
	allowed := make([]bool, len(resources))
	within := make([]bounds, len(resources))
	every := true
	for i, resource := range resources {
		ok, _, b, err := h.srv.allowed(ctx, resource)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		allowed[i], within[i] = ok, b
		every = every && ok
	}
	read := func() (*placementv1.AdviseResponse, protocolcache.Depends, error) {
		var d protocolcache.Depends
		out := &placementv1.AdviseResponse{}
		for i, resource := range resources {
			a := &placementv1.Advice{Resource: resource}
			if allowed[i] {
				cs, err := h.srv.store.advise(ctx, service, resource, max(pol.candidates, within[i].least), &d)
				if err != nil {
					return nil, d, err
				}
				a.Carriers = uint32(pol.carriers(cs, within[i]))
				for _, c := range cs {
					a.Candidates = append(a.Candidates, &placementv1.Candidate{
						Peer: c.peer, Holds: c.holds, Room: c.room, Handling: c.handling, Addresses: c.addresses,
						Port: uint32(c.port), Protocol: c.protocol, Transport: c.transport,
					})
				}
			}
			out.Advice = append(out.Advice, a)
		}
		return out, d, nil
	}
	header := req.Header()
	if !every {
		header = http.Header{}
	}
	res, bound, err := protocolcache.Bound(h.srv.watches, header, read)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return protocolcache.MarkedResponse(connect.NewResponse(res), bound), nil
}

// Provision is whether the calling node's service may start an instance of a
// resource (D19): refused for one not deployed here, or a node with no room.
func (h handler) Provision(ctx context.Context, req *connect.Request[placementv1.ProvisionRequest]) (*connect.Response[placementv1.ProvisionResponse], error) {
	if err := h.srv.closing(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	service, resource := req.Msg.GetService(), req.Msg.GetResource()
	if service == "" || resource == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("placement: provisioning names a service and a resource"))
	}
	from, err := h.srv.from(ctx, req.Header())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	ok, reason, b, err := h.srv.allowed(ctx, resource)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if !ok {
		return connect.NewResponse(&placementv1.ProvisionResponse{Reason: reason}), nil
	}

	seen, reported, err := h.srv.store.sightOf(ctx, from.String(), service)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if reported && seen.room <= 0 {
		return connect.NewResponse(&placementv1.ProvisionResponse{Reason: "no room"}), nil
	}
	if b.most == 0 {
		return connect.NewResponse(&placementv1.ProvisionResponse{Allowed: true}), nil
	}
	// A CEILING IS COUNTED WHERE IT IS WRITTEN: on the leader, the grant recorded in
	// the commit that counted the others.
	conn, err := h.srv.leader(req.Header())
	if err != nil {
		return nil, err
	}
	if conn != nil {
		defer conn.Close()
		out := connect.NewRequest(req.Msg)
		out.Header().Set(forHeader, from.String())
		return placementv1connect.NewPlacementServiceClient(conn.HTTP(), conn.URL(), codec.Option()).Provision(ctx, out)
	}
	granted, err := h.srv.store.grant(ctx, from.String(), service, resource, b.most)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if !granted {
		return connect.NewResponse(&placementv1.ProvisionResponse{Reason: fmt.Sprintf("already at its most instances, %d", b.most)}), nil
	}
	return connect.NewResponse(&placementv1.ProvisionResponse{Allowed: true}), nil
}

// Watch is a reader's session over the advice it caches.
func (h handler) Watch(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
	return h.srv.watches.Watch(ctx, stream)
}

// Forget releases entries a reader no longer caches.
func (h handler) Forget(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
	return connect.NewResponse(h.srv.watches.Forget(req.Msg)), nil
}

// distinct is placements each named once, a later one of the same identity
// dropped, one naming no resource with it.
func distinct(in []*placementv1.Placement) []placed {
	out := make([]placed, 0, len(in))
	for _, p := range in {
		q := placed{resource: p.GetResource(), protocol: p.GetProtocol(), transport: p.GetTransport(), port: int(p.GetPort())}
		if q.resource != "" && !slices.ContainsFunc(out, q.same) {
			out = append(out, q)
		}
	}
	return out
}
