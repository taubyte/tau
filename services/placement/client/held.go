package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"connectrpc.com/connect"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	heldv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1/heldv1connect"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
)

// HeldProtocol is where a node's reporting services answer placement's garbage
// collector: one protocol per node, the request naming the service.
var HeldProtocol = rpc.Protocol(heldv1connect.HeldServiceName)

// heldKey is what a node keeps its reporting services under.
type heldKey struct{}

// holders is a node's reporting services, by name, answering on HeldProtocol from
// the first that reports until the last stops.
type holders struct {
	sync.Mutex
	by     map[string]Reports
	server *rpc.Server
}

// Holding is one service registered on its node's holders until Close.
type Holding struct {
	on      *holders
	service string
}

// Hold registers r as service on node, serving HeldProtocol while any is: what a
// reporting service answers placement's garbage collector with.
func Hold(ctx context.Context, node taupeer.Node, service string, r Reports) (*Holding, error) {
	on := taupeer.Kept[holders](node, heldKey{})
	on.Lock()
	defer on.Unlock()
	if on.by == nil {
		on.by = map[string]Reports{}
	}
	if on.server == nil {
		mux := http.NewServeMux()
		mux.Handle(heldv1connect.NewHeldServiceHandler(heldHandler{on}, codec.Option()))
		server, err := rpc.Listen(ctx, node.Host(), HeldProtocol, mux)
		if err != nil {
			return nil, fmt.Errorf("placement: answering on %s: %w", HeldProtocol, err)
		}
		on.server = server
	}
	on.by[service] = r
	return &Holding{on: on, service: service}, nil
}

func (h *Holding) Close() error {
	h.on.Lock()
	defer h.on.Unlock()
	delete(h.on.by, h.service)
	if len(h.on.by) > 0 || h.on.server == nil {
		return nil
	}
	err := h.on.server.Close()
	h.on.server = nil
	return err
}

// Releases is a reporting service that lets a resource go when placement's garbage
// collector finds it on more nodes than it may run on. A service that is not one
// releases nothing.
type Releases interface {
	// Release lets resource go on this node, or answers ErrKept for one it keeps
	// whatever the count.
	Release(ctx context.Context, resource string) error
}

// ErrKept is a resource its service keeps however many nodes hold it: what its
// instances hold is theirs.
var ErrKept = errors.New("placement: this resource is kept where it runs")

// heldHandler answers what a service of this node holds now, and lets a resource of
// one go.
type heldHandler struct{ on *holders }

var _ heldv1connect.HeldServiceHandler = heldHandler{}

var (
	errNotHeld   = errors.New("placement: this node runs no such service")
	errNoRelease = errors.New("placement: this service releases nothing")
	errNoneNamed = errors.New("placement: a release names a resource")
)

func (h heldHandler) reporter(service string) (Reports, error) {
	h.on.Lock()
	defer h.on.Unlock()
	r, ok := h.on.by[service]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errNotHeld)
	}
	return r, nil
}

func (h heldHandler) Placements(_ context.Context, req *connect.Request[heldv1.PlacementsRequest]) (*connect.Response[heldv1.PlacementsResponse], error) {
	r, err := h.reporter(req.Msg.GetService())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&heldv1.PlacementsResponse{Placements: placementsOf(r)}), nil
}

func (h heldHandler) Release(ctx context.Context, req *connect.Request[heldv1.ReleaseRequest]) (*connect.Response[heldv1.ReleaseResponse], error) {
	if req.Msg.GetResource() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errNoneNamed)
	}
	r, err := h.reporter(req.Msg.GetService())
	if err != nil {
		return nil, err
	}
	rel, ok := r.(Releases)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, errNoRelease)
	}
	switch err := rel.Release(ctx, req.Msg.GetResource()); {
	case errors.Is(err, ErrKept):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	case err != nil:
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return connect.NewResponse(&heldv1.ReleaseResponse{Placements: placementsOf(r)}), nil
}

// placementsOf is what r holds now, as its report says.
func placementsOf(r Reports) []*placementv1.Placement {
	var out []*placementv1.Placement
	for _, p := range r.Report().Placements {
		out = append(out, &placementv1.Placement{Resource: p.Resource, Port: uint32(p.Port), Protocol: p.Protocol, Transport: p.Transport})
	}
	return out
}
