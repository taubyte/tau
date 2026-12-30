// Package client is how other services reach placement: its client, its name and
// the types its answers carry.
package client

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
)

// ErrUnreachable is a client that finds no placement node to ask.
var ErrUnreachable = errors.New("placement: no placement node is reachable")

var reportLog = logging.Logger("tau.placement.report")

// Candidate is a node that can serve a resource.
type Candidate struct {
	Peer peer.ID
	// Holds is whether the node holds the resource already.
	Holds    bool
	Room     float64
	Handling uint64
	// Addresses is where clients reach the node.
	Addresses []string
	// Port, Protocol and Transport are the socket a node holding the resource holds
	// it on.
	Port                int
	Protocol, Transport string
}

// Advice is a resource's candidates, and how many of them should hold it now.
type Advice struct {
	Candidates []Candidate
	Carriers   int
}

// Placement is one thing a service holds: a worker's deployment, a gateway's domain
// it holds a certificate for, a proxy's socket, which says where a client connects.
type Placement struct {
	Resource            string
	Port                int
	Protocol, Transport string
}

// Report is what a service tells placement of itself.
type Report struct {
	// Room is its own estimate of its free capacity, between 0 and 1.
	Room float64
	// Handling is how much it is handling now: requests, connections or calls in
	// flight.
	Handling uint64
	// Placements is everything it holds now.
	Placements []Placement
	// Addresses is where clients reach its node, for a service they reach directly.
	Addresses []string
}

// Listener is one proxy resource placement has a proxy carry.
type Listener struct {
	Project, Environment string
	// Scope is the namespace chain holding it, outermost first.
	Scope []string
	Name  string
}

// Reports is a service that reports to placement: what it says at each report.
type Reports interface {
	Report() Report
}

// Client is placement as the services it places reach it: a service reports
// itself (Update) and asks before it starts an instance (Provision), a reader asks
// which nodes serve a resource (Advise), and a proxy which proxy resources it
// carries (Listeners). An answer read from a placement node
// elsewhere is cached until that node says it changed, or the session it was bound
// to ends (pkg/protocolcache), so no request waits on placement. Placement on the
// reader's own node is asked directly.
type Client struct {
	node      taupeer.Node
	w         *protocolcache.Watcher[*node]
	advice    *protocolcache.Cache[*node, adviceRead, Advice]
	listeners *protocolcache.Cache[*node, listenersRead, []Listener]

	mu    sync.Mutex
	conns map[peer.ID]*rpc.Client
}

// New is placement as a client on n reaches it, wherever discovery finds it.
func New(n taupeer.Node) *Client {
	w := protocolcache.NewWatcher[*node](placements{n}, protocolcache.DefaultWatcherLimits)
	return &Client{
		node: n, w: w,
		advice:    protocolcache.NewCache[*node, adviceRead, Advice](w, protocolcache.DefaultCacheLimits, nil),
		listeners: protocolcache.NewCache[*node, listenersRead, []Listener](w, protocolcache.DefaultCacheLimits, nil),
		conns:     map[peer.ID]*rpc.Client{},
	}
}

// Live is how many placement nodes this client holds a live session on.
func (c *Client) Live() int { return c.w.Live() }

// Kept is how many advice answers this client keeps.
func (c *Client) Kept() int { return c.advice.Len() }

// Drop forgets the advice kept for a service's resource, releasing it where it was
// bound.
func (c *Client) Drop(service, resource string) {
	c.advice.Forget(adviceRead{service: service, resource: resource})
}

// Close ends every session and forgets every answer.
func (c *Client) Close() error {
	c.w.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, conn := range c.conns {
		conn.Close()
		delete(c.conns, id)
	}
	return nil
}

// placements is where a reader finds the placement nodes it caches advice through.
// It is not protocolcache.Retrying: what placement says is a hint, which dns,
// primitives and the worker's client each have an answer of their own to when
// placement cannot be asked, and which a proxy's sweep and a worker's standing step
// ask again next time, so a read finding no placement node fails at once rather
// than hold up every request for the node's retry.
type placements struct{ node taupeer.Node }

func (p placements) Found() ([]peer.ID, error) { return found(p.node) }

// found is every placement node discovery finds from node, node first when it is
// one.
func found(node taupeer.Node) ([]peer.ID, error) {
	ids := discovery.Find(node, Protocol).Known()
	if len(ids) == 0 {
		return nil, ErrUnreachable
	}
	return ids, nil
}

func (p placements) Dial(id peer.ID) (*node, error) {
	conn, err := rpc.NewClient(p.node.Host(), id, Protocol)
	if err != nil {
		return nil, err
	}
	return &node{conn: conn, svc: placementv1connect.NewPlacementServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

// node is one placement node a reader caches advice through.
type node struct {
	conn *rpc.Client
	svc  placementv1connect.PlacementServiceClient
}

func (n *node) Watch(ctx context.Context) (protocolcache.Stream, error) {
	return n.svc.Watch(ctx, connect.NewRequest(&protocolcachev1.WatchRequest{}))
}

func (n *node) Forget(ctx context.Context, session string, entries []uint64) error {
	_, err := n.svc.Forget(ctx, connect.NewRequest(&protocolcachev1.ForgetRequest{Session: session, Entries: entries}))
	return err
}

func (n *node) Close() error {
	n.conn.Close()
	return nil
}

// adviceRead is one resource's advice a reader caches.
type adviceRead struct{ service, resource string }

func (r adviceRead) From(ctx context.Context, n *node, b protocolcache.Bind) (Advice, bool, error) {
	req := connect.NewRequest(&placementv1.AdviseRequest{Service: r.service, Resources: []string{r.resource}})
	b.On(req.Header())
	res, err := n.svc.Advise(ctx, req)
	if err != nil {
		return Advice{}, false, err
	}
	a, err := adviceOf(res.Msg)
	return a, protocolcache.WasBound(res.Header(), nil), err
}

func adviceOf(res *placementv1.AdviseResponse) (Advice, error) {
	if len(res.GetAdvice()) != 1 {
		return Advice{}, errors.New("placement: an answer about one resource names another number")
	}
	got := res.GetAdvice()[0]
	out := Advice{Carriers: int(got.GetCarriers())}
	for _, c := range got.GetCandidates() {
		id, err := peer.Decode(c.GetPeer())
		if err != nil {
			return Advice{}, err
		}
		out.Candidates = append(out.Candidates, Candidate{
			Peer: id, Holds: c.GetHolds(), Room: c.GetRoom(), Handling: c.GetHandling(), Addresses: c.GetAddresses(),
			Port: int(c.GetPort()), Protocol: c.GetProtocol(), Transport: c.GetTransport(),
		})
	}
	return out, nil
}

// Advise is the nodes of service that can serve resource, those holding it first.
func (c *Client) Advise(ctx context.Context, service, resource string) ([]Candidate, error) {
	a, err := c.advised(ctx, service, resource)
	return a.Candidates, err
}

// Carried is the candidates to use for resource now: the first of them, as many as
// placement says, every socket of each.
func (c *Client) Carried(ctx context.Context, service, resource string) ([]Candidate, error) {
	a, err := c.advised(ctx, service, resource)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	use := map[peer.ID]bool{}
	for _, cand := range a.Candidates {
		if !use[cand.Peer] && len(use) >= a.Carriers {
			continue
		}
		use[cand.Peer] = true
		out = append(out, cand)
	}
	return out, nil
}

// Carrying is whether the node self should hold resource now: one of those Carried,
// or any node while placement knows none of service's.
func (c *Client) Carrying(ctx context.Context, service, resource string, self peer.ID) (bool, error) {
	a, err := c.advised(ctx, service, resource)
	if err != nil {
		return false, err
	}
	if len(a.Candidates) == 0 {
		return true, nil
	}
	carried, err := c.Carried(ctx, service, resource)
	if err != nil {
		return false, err
	}
	for _, cand := range carried {
		if cand.Peer == self {
			return true, nil
		}
	}
	return false, nil
}

func (c *Client) advised(ctx context.Context, service, resource string) (Advice, error) {
	return rpc.Read(ctx, rpc.RetryOf(c.node), rpc.LostReads{}, c.advice, adviceRead{service: service, resource: resource})
}

// Tell has to told whenever an answer this client caches changes.
func (c *Client) Tell(to protocolcache.Changed) {
	c.advice.Tell(to)
	c.listeners.Tell(to)
}

// Listeners is every proxy resource placement has this node's proxy carry.
func (c *Client) Listeners(ctx context.Context) ([]Listener, error) {
	return rpc.Read(ctx, rpc.RetryOf(c.node), rpc.LostReads{}, c.listeners, listenersRead{})
}

// listenersRead is the proxy resources a proxy carries, as it caches them.
type listenersRead struct{}

func (listenersRead) From(ctx context.Context, n *node, b protocolcache.Bind) ([]Listener, bool, error) {
	req := connect.NewRequest(&placementv1.ListenersRequest{})
	b.On(req.Header())
	res, err := n.svc.Listeners(ctx, req)
	if err != nil {
		return nil, false, err
	}
	out := make([]Listener, 0, len(res.Msg.GetListeners()))
	for _, l := range res.Msg.GetListeners() {
		out = append(out, Listener{Project: l.GetProject(), Environment: l.GetEnvironment(), Scope: l.GetScope(), Name: l.GetName()})
	}
	return out, protocolcache.WasBound(res.Header(), nil), nil
}

// Update reports this node's service.
func (c *Client) Update(ctx context.Context, service string, r Report) error {
	req := &placementv1.UpdateRequest{Service: service, Room: r.Room, Handling: r.Handling, Addresses: r.Addresses}
	for _, p := range r.Placements {
		req.Placements = append(req.Placements, &placementv1.Placement{Resource: p.Resource, Port: uint32(p.Port), Protocol: p.Protocol, Transport: p.Transport})
	}
	return c.first(ctx, func(api unary) error {
		_, err := api.Update(ctx, connect.NewRequest(req))
		return err
	})
}

// Reporting reports what r says for service at once and then every every, until
// ctx ends, and answers placement's garbage collector with it meanwhile.
func (c *Client) Reporting(ctx context.Context, service string, every time.Duration, r Reports) {
	if held, err := Hold(ctx, c.node, service, r); err != nil {
		reportLog.Warnf("%s answering placement's checks: %v", service, err)
	} else {
		defer held.Close()
	}
	// A REPORT PLACEMENT COULD NOT TAKE IS TRIED AGAIN by the node's backoff, within the
	// interval, so a cloud that has just booted converges in seconds, not intervals.
	retry := rpc.RetryOf(c.node).Defaults()
	retry.For = min(retry.For, every)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		err := retry.Do(ctx, func() error { return c.Update(ctx, service, r.Report()) })
		if err != nil && ctx.Err() == nil {
			reportLog.Debugf("%s reporting: %v", service, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Provision is whether this node's service may start an instance of resource, and
// why not when it may not.
func (c *Client) Provision(ctx context.Context, service, resource string) (bool, string, error) {
	var res *connect.Response[placementv1.ProvisionResponse]
	err := c.first(ctx, func(api unary) error {
		var err error
		res, err = api.Provision(ctx, connect.NewRequest(&placementv1.ProvisionRequest{Service: service, Resource: resource}))
		return err
	})
	if err != nil {
		return false, "", err
	}
	return res.Msg.GetAllowed(), res.Msg.GetReason(), nil
}

// unary is the part of placement a client calls without a stream.
type unary interface {
	Update(context.Context, *connect.Request[placementv1.UpdateRequest]) (*connect.Response[placementv1.UpdateResponse], error)
	Provision(context.Context, *connect.Request[placementv1.ProvisionRequest]) (*connect.Response[placementv1.ProvisionResponse], error)
}

// first calls fn on placement's nodes, this one first, until one answers; an answer
// about the request itself ends it. A placement no node is known to run yet is waited
// for by the node's retry, as a client reaching any service waits for it.
func (c *Client) first(ctx context.Context, fn func(api unary) error) error {
	var known []peer.ID
	err := rpc.RetryOf(c.node).Do(ctx, func() (err error) {
		known, err = found(c.node)
		return err
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range known {
		conn, err := c.conn(id)
		if err == nil {
			err = fn(placementv1connect.NewPlacementServiceClient(conn.HTTP(), conn.URL(), codec.Option()))
		}
		if err == nil || connect.CodeOf(err) == connect.CodeInvalidArgument {
			return err
		}
		failures = append(failures, fmt.Errorf("%s: %w", id, err))
	}
	return fmt.Errorf("%w: %w", ErrUnreachable, errors.Join(failures...))
}

func (c *Client) conn(id peer.ID) (*rpc.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conn, ok := c.conns[id]; ok {
		return conn, nil
	}
	conn, err := rpc.NewClient(c.node.Host(), id, Protocol)
	if err != nil {
		return nil, err
	}
	c.conns[id] = conn
	return conn, nil
}
