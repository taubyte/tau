// Package service is what an instance and the services it runs agree on: a
// service's package New creates it, Start starts it on an instance's Host, from
// which it builds what it runs on, and Close stops it.
package service

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
)

// Service is one service an instance runs. Each service's own interface embeds it.
// Its package's New(h Host) makes it on the host of the node it runs on: it reads
// its section, refuses a config it cannot run with, and builds what starts nothing.
type Service interface {
	// Descriptor is what it says about itself.
	Descriptor() Descriptor

	// Start opens what takes part in the cloud, its stores, groups, listeners and
	// loops, and serves.
	Start(ctx context.Context) error

	// Close stops it, started or not. The instance closes its services in the
	// reverse of the order it made them.
	Close() error
}

// Descriptor is what a service says about itself, so whoever composes a node knows
// it from it alone.
type Descriptor struct {
	// Name is the service's name, in a node's service list and in discovery.
	Name string

	// Protocol is the libp2p protocol it answers on, empty when it answers none.
	Protocol protocol.ID

	// Public is a service clients reach over HTTP: it attaches to its node's HTTP
	// (D111). Everything else answers other tau nodes only.
	Public bool

	// OnlyNamed is a service a node runs only when its list names it, never as part
	// of running everything.
	OnlyNamed bool

	// CloudWide is a service whose section every node of the cloud carries, and
	// every service on it reads beside its own.
	CloudWide bool
}

// Host is what an instance gives each service it runs.
type Host interface {
	// Peer is the instance's peer: its host, gossip, blockstore and datastore,
	// which everything a service runs on is built from.
	Peer() peer.Node

	// Running is every service running on this instance, under the name the
	// config gave it.
	Running() []Running

	// Config decodes the service's section of the instance's config into into,
	// by yaml. With no section it leaves into as it was.
	Config(into any) error

	// Root is the instance's own directory.
	Root() string

	// Cloud is the cloud this instance belongs to, which scopes what it gossips.
	Cloud() string

	// Region is the region this instance serves, empty in a cloud with no regions.
	Region() string

	// Now is the instance's clock, so a test that moves time moves everything on it.
	Now() time.Time

	// What the instance serves itself.
	Locals
}

// Locals is what the node a service runs on serves itself. Who serves a protocol
// anywhere is the node's p2p discovery (discovery.Find), not this.
type Locals interface {
	// Local is the service this node serves id with, when it does. A client reaches a
	// service through discovery, this node included; a service read through Local is
	// one assumed to be on this node (scripts/locality_test.go).
	Local(id protocol.ID) (Service, bool)

	// Serve says this node serves id with s. The first to say so is what the node
	// serves id with, so whoever composes a node can serve a protocol before its
	// own service does: a mocked version, for a test.
	Serve(id protocol.ID, s Service)
}

// Running is one service running on an instance. A Name is empty for something the
// instance runs that is not a service it was configured with.
type Running struct {
	Name    string
	Service any
}

// Public is a service a client reaches over HTTP: it attaches to its node's HTTP, as
// v1's services did, and the node routes a request for <name>.tau.<cloud> to its
// handler by host name (D108, D111). It binds no port of its own.
type Public interface {
	Public() http.Handler

	// Certificate answers a handshake for its name, <name>.tau.<cloud>: the cloud's
	// certificate, or an error in a cloud that issues none.
	Certificate(*tls.ClientHelloInfo) (*tls.Certificate, error)
}

// Front answers a node's HTTP for every name no public service on it holds, and
// the handshakes for them: a gateway.
type Front interface {
	Handler() http.Handler
	Certificate(*tls.ClientHelloInfo) (*tls.Certificate, error)
}

// Databases is the instance's replicated databases, one per name, shared by all
// that runs on it: two opens of one name on one peer would be two replicas over one
// store. A database keeps the T retention reads, which the service it belongs to
// hands it on the first open. The instance closes them.
type Databases interface {
	Database(name string, retention kvdb.Retention) (kvdb.Instance, error)
}

// Served is a node's Locals; its zero value serves nothing.
type Served struct {
	mu    sync.Mutex
	local map[protocol.ID]Service
}

func (s *Served) Serve(id protocol.ID, svc Service) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.local == nil {
		s.local = map[protocol.ID]Service{}
	}
	if _, taken := s.local[id]; !taken {
		s.local[id] = svc
	}
}

func (s *Served) Local(id protocol.ID) (Service, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.local[id]
	return v, ok
}

func without(ids []libp2ppeer.ID, self libp2ppeer.ID) []libp2ppeer.ID {
	out := make([]libp2ppeer.ID, 0, len(ids))
	for _, id := range ids {
		if id != self {
			out = append(out, id)
		}
	}
	return out
}

// ErrNoneRuns is a service no node is known to run.
var ErrNoneRuns = errors.New("service: no node is known to run it")

// Get is the service running on this instance that is a T: how one service reaches
// another beside it, with no hop and no name.
func Get[T any](h Host) (T, bool) {
	for _, r := range h.Running() {
		if t, ok := r.Service.(T); ok {
			return t, true
		}
	}
	var zero T
	return zero, false
}

// Dialer opens a client of T from h onto the node at p: how a client package speaks
// its service's protocol.
type Dialer[T any] interface {
	Dial(h host.Host, p libp2ppeer.ID) (T, error)
}

// Reach is the service serving id as a client on node reaches it: dial opens it on
// the node discovery names first, which is this one when it serves id, reached in
// memory (rpc.Self).
func Reach[T any](node peer.Node, id protocol.ID, dial Dialer[T]) *rpc.Reacher[T] {
	return rpc.Reach(rpc.RetryOf(node), discovered{node: node, id: id}, from[T]{h: node.Host(), dial: dial})
}

// discovered picks the node discovery names first for id.
type discovered struct {
	node peer.Node
	id   protocol.ID
}

func (d discovered) Pick(context.Context) (libp2ppeer.ID, error) {
	found, err := Found(d.node, d.id)
	if err != nil {
		return "", err
	}
	return found[0], nil
}

// from dials from one host.
type from[T any] struct {
	h    host.Host
	dial Dialer[T]
}

func (f from[T]) Dial(p libp2ppeer.ID) (T, error) { return f.dial.Dial(f.h, p) }

// Local is the service h's node serves id with, as a T, when it serves id with one.
func Local[T any](h Host, id protocol.ID) (T, bool) {
	svc, ok := h.Local(id)
	if !ok {
		var zero T
		return zero, false
	}
	t, ok := svc.(T)
	return t, ok
}

// Serving is every node discovery finds serving id, node itself left out.
func Serving(node peer.Node, id protocol.ID) []libp2ppeer.ID {
	found := discovery.Find(node, id).Known()
	if len(found) == 0 {
		return nil
	}
	return without(found, node.ID())
}

// Found is every node discovery finds serving id, node first when it does, or why
// there are none.
func Found(node peer.Node, id protocol.ID) ([]libp2ppeer.ID, error) {
	out := discovery.Find(node, id).Known()
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNoneRuns, id)
	}
	return out, nil
}

// Lone runs services on one peer outside an instance: what a test or a dream harness
// composes. Each service started is beside the ones started before it, and found
// there by what it serves.
type Lone struct {
	node  peer.Node
	cloud string
	*Served

	mu      sync.Mutex
	running []Running
}

// On is a Lone over p, in cloud.
func On(p peer.Node, cloud string) *Lone {
	return &Lone{node: p, cloud: cloud, Served: &Served{}}
}

// Host is the peer as the service called name, made on it, sees it: its own scope of
// the peer, and no configuration or directory of its own.
func (l *Lone) Host(name string) (Host, error) {
	scope, err := l.node.Scope(name)
	if err != nil {
		return nil, err
	}
	return loneHost{l: l, peer: scope}, nil
}

// Start starts s, made on l's Host, under name.
func (l *Lone) Start(ctx context.Context, name string, s Service) error {
	if err := s.Start(ctx); err != nil {
		return err
	}
	l.mu.Lock()
	l.running = append(l.running, Running{Name: name, Service: s})
	l.mu.Unlock()
	return nil
}

type loneHost struct {
	l    *Lone
	peer peer.Node
}

func (h loneHost) Local(id protocol.ID) (Service, bool) { return h.l.Local(id) }
func (h loneHost) Serve(id protocol.ID, svc Service)    { h.l.Serve(id, svc) }

func (h loneHost) Peer() peer.Node { return h.peer }
func (h loneHost) Running() []Running {
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	return slices.Clone(h.l.running)
}
func (loneHost) Config(any) error { return nil }
func (loneHost) Root() string     { return "" }
func (h loneHost) Cloud() string  { return h.l.cloud }
func (loneHost) Region() string   { return "" }
func (loneHost) Now() time.Time   { return time.Now() }
