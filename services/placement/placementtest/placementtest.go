// Package placementtest is placement on the network for the tests of services that
// ask it: the advice and the listeners a test sets, answered as placement answers
// them, with a reader's session told when they change, found by discovery as
// placement is.
package placementtest

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	placements "github.com/taubyte/tau/services/placement/client"
)

// Placement answers the advice a test set, and records what it was asked and told.
type Placement struct {
	placementv1connect.UnimplementedPlacementServiceHandler

	watches *protocolcache.Server

	mu        sync.Mutex
	advice    map[resource]placements.Advice
	every     map[string]placements.Advice
	listeners map[libp2ppeer.ID][]placements.Listener
	failing   error
	unsaid    error
	asked     []string
	updates   map[string][]*placementv1.UpdateRequest
}

// resource is what one advice is about.
type resource struct{ service, name string }

// Serve runs placement on in until the test ends.
func Serve(t testing.TB, in *servicetest.Instance) *Placement {
	t.Helper()
	p := &Placement{
		watches:   protocolcache.NewServer(protocolcache.DefaultLimits, nil),
		advice:    map[resource]placements.Advice{},
		every:     map[string]placements.Advice{},
		listeners: map[libp2ppeer.ID][]placements.Listener{},
		updates:   map[string][]*placementv1.UpdateRequest{},
	}
	t.Cleanup(p.watches.Close)
	mux := http.NewServeMux()
	mux.Handle(placementv1connect.NewPlacementServiceHandler(p, codec.Option()))
	srv, err := rpc.Listen(t.Context(), in.Host(), placements.Protocol, mux)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return p
}

// Set is placement's advice for one resource of service from now on.
func (p *Placement) Set(service, name string, a placements.Advice) {
	p.mu.Lock()
	p.advice[resource{service, name}] = a
	p.mu.Unlock()
	p.watches.Changed(key(service, name))
}

// SetEvery is the advice for every resource of service nothing was Set for, as
// placement answers a service any of whose nodes takes any resource.
func (p *Placement) SetEvery(service string, a placements.Advice) {
	p.mu.Lock()
	p.every[service] = a
	p.mu.Unlock()
	p.watches.Changed(service)
}

// SetListeners is the proxy resources the proxy on node carries from now on.
func (p *Placement) SetListeners(node libp2ppeer.ID, ls ...placements.Listener) {
	p.mu.Lock()
	p.listeners[node] = ls
	p.mu.Unlock()
	p.watches.Changed(listenersKey(node))
}

func listenersKey(node libp2ppeer.ID) string { return "listeners/" + node.String() }

// Fail has every ask answered with err, as a placement that cannot answer; nil
// answers again.
func (p *Placement) Fail(err error) {
	p.mu.Lock()
	p.failing = err
	p.mu.Unlock()
	p.watches.Reset()
}

// FailListeners has every ask of what a proxy carries answered with err, as a
// placement that cannot say it, while advice is still given; nil answers again.
func (p *Placement) FailListeners(err error) {
	p.mu.Lock()
	p.unsaid = err
	p.mu.Unlock()
	p.watches.Reset()
}

// Asked is every resource advice was asked about, in order.
func (p *Placement) Asked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asked...)
}

// Updates is every report service's nodes made.
func (p *Placement) Updates(service string) []*placementv1.UpdateRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*placementv1.UpdateRequest(nil), p.updates[service]...)
}

func key(service, name string) string { return service + "/" + name }

func (p *Placement) Advise(_ context.Context, req *connect.Request[placementv1.AdviseRequest]) (*connect.Response[placementv1.AdviseResponse], error) {
	service, names := req.Msg.GetService(), req.Msg.GetResources()
	read := func() (*placementv1.AdviseResponse, protocolcache.Depends, error) {
		var d protocolcache.Depends
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.failing != nil {
			return nil, d, p.failing
		}
		out := &placementv1.AdviseResponse{}
		for _, name := range names {
			d.Read(key(service, name))
			d.Read(service)
			a, ok := p.advice[resource{service, name}]
			if !ok {
				a = p.every[service]
			}
			wire := &placementv1.Advice{Resource: name, Carriers: uint32(a.Carriers)}
			for _, c := range a.Candidates {
				wire.Candidates = append(wire.Candidates, &placementv1.Candidate{
					Peer: c.Peer.String(), Holds: c.Holds, Room: c.Room, Handling: c.Handling, Addresses: c.Addresses,
					Port: uint32(c.Port), Protocol: c.Protocol, Transport: c.Transport,
				})
			}
			out.Advice = append(out.Advice, wire)
		}
		return out, d, nil
	}
	// THE ASK IS RECORDED ONCE, outside the read: a read bound to a session is made
	// twice, to see nothing changed while it was bound.
	p.mu.Lock()
	p.asked = append(p.asked, names...)
	p.mu.Unlock()
	res, bound, err := protocolcache.Bound(p.watches, req.Header(), read)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return protocolcache.MarkedResponse(connect.NewResponse(res), bound), nil
}

func (p *Placement) Listeners(ctx context.Context, req *connect.Request[placementv1.ListenersRequest]) (*connect.Response[placementv1.ListenersResponse], error) {
	node, err := rpc.RemotePeer(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	read := func() (*placementv1.ListenersResponse, protocolcache.Depends, error) {
		var d protocolcache.Depends
		d.Read(listenersKey(node))
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.failing != nil {
			return nil, d, p.failing
		}
		if p.unsaid != nil {
			return nil, d, p.unsaid
		}
		out := &placementv1.ListenersResponse{}
		for _, l := range p.listeners[node] {
			out.Listeners = append(out.Listeners, &placementv1.Listener{Project: l.Project, Environment: l.Environment, Scope: l.Scope, Name: l.Name})
		}
		return out, d, nil
	}
	res, bound, err := protocolcache.Bound(p.watches, req.Header(), read)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return protocolcache.MarkedResponse(connect.NewResponse(res), bound), nil
}

func (p *Placement) Update(_ context.Context, req *connect.Request[placementv1.UpdateRequest]) (*connect.Response[placementv1.UpdateResponse], error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.updates[req.Msg.GetService()] = append(p.updates[req.Msg.GetService()], req.Msg)
	return connect.NewResponse(&placementv1.UpdateResponse{}), nil
}

func (p *Placement) Provision(context.Context, *connect.Request[placementv1.ProvisionRequest]) (*connect.Response[placementv1.ProvisionResponse], error) {
	return connect.NewResponse(&placementv1.ProvisionResponse{Allowed: true}), nil
}

func (p *Placement) Watch(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
	return p.watches.Watch(ctx, stream)
}

func (p *Placement) Forget(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
	return connect.NewResponse(p.watches.Forget(req.Msg)), nil
}
