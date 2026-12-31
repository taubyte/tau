// Package registry keeps what builds make. An artifact is named by the project, the
// environment, the resource and the commit it was built for; its bytes are a DAG on
// the node's own DAG, pinned by the registry on as many of the region's registry nodes
// as the region's settings say. A build holds what it made on its own node and names
// the DAG in its keep, and the registry fetches it from there. Bytes two artifacts
// share are one DAG. An image is a tree (pkg/filetree): its archive's files, each a
// DAG of its own, so two images share the layers they have in common.
//
// Which artifacts exist, and which nodes hold each one's bytes, is an index: a musql
// database on a raft group of the registry's nodes. Which nodes should hold a root is
// rendezvous over the registry nodes discovery finds, so every node computes the same
// answer, and each moves its own copies to match it (repair.go): it fetches what it
// should hold, and lets go of what it should not once every node that should holds
// it.
//
// An environment keeps as many builds of each resource, and as much in all, as its
// project says and the region says where it does not (limits.go).
package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ipfs/go-cid"
	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/namespace"
	logging "github.com/ipfs/go-log/v2"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1/registryv1connect"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/registry/client"
)

var logger = logging.Logger("tau.registry")

var errClosed = errors.New("registry: closed")

// Timing is how long the registry waits on what it does.
type Timing struct {
	// Repair is how often a node checks its copies against the index when nothing
	// woke it sooner: a registry node joining or leaving changes who should hold
	// what without changing the index.
	Repair time.Duration

	// Keep is how long a keep waits for its bytes to be held by as many nodes as
	// the region's barrier says.
	Keep time.Duration

	// Fetch bounds fetching one artifact's bytes from its holders.
	Fetch time.Duration

	// Verify is how often a node settles its pins with what it holds and checks
	// every block of that, telling the node what rotted to fetch it again.
	Verify time.Duration
}

// DefaultTiming is the registry's timing unless a test says otherwise.
var DefaultTiming = Timing{Repair: 30 * time.Second, Keep: 2 * time.Minute, Fetch: 10 * time.Minute, Verify: time.Hour}

// settings is where the region's settings are read: cm, through a client that keeps
// them.
type settings interface {
	Settings(ctx context.Context) (cm.Region, error)
	Close() error
}

// Option configures the registry.
type Option func(*Timing)

// withTiming has the registry wait as t says.
func withTiming(t Timing) Option { return func(o *Timing) { *o = t } }

// New makes the registry on its node.
func New(h service.Host, opts ...Option) (service.Service, error) {
	t := DefaultTiming
	for _, apply := range opts {
		apply(&t)
	}
	if t.Repair <= 0 || t.Keep <= 0 || t.Fetch <= 0 || t.Verify <= 0 {
		return nil, errors.New("registry: every wait is positive")
	}
	return &server{h: h, timing: t, changed: newSignal()}, nil
}

type server struct {
	h      service.Host
	timing Timing
	self   libp2ppeer.ID

	region      settings
	deployments deployments
	projects    *projects
	peers       discovery.Resolver
	reach       *client.Client
	blocks      *blocks
	local       holdings
	db          *raftsql.Database
	index       *index
	changed     *signal
	// watches is the sessions of readers caching what this node resolved.
	watches *protocolcache.Server
	server  *rpc.Server

	// pinned is every root a read is streaming from here or a keep or a fetch is
	// writing, each held on the node for as long, whatever this node holds; a
	// repair lets none of them go.
	pinMu  sync.Mutex
	pinned map[cid.Cid]int

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	lifecycle sync.Mutex
	closed    bool
}

func (s *server) Descriptor() service.Descriptor { return client.Descriptor }

// Start runs the registry on its node: its index on the node's raft groups, its
// bytes in its own DAG, its answers on its protocol, and its repair.
func (s *server) Start(ctx context.Context) error {
	h := s.h
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return errors.New("registry: its node opens no raft groups")
	}
	p := h.Peer()
	s.self = p.ID()
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.pinned = map[cid.Cid]int{}
	s.region = cm.New(p).Settings()
	s.deployments = manifests.New(p).Table()
	s.peers = discovery.Find(p, client.Protocol)
	s.reach = client.New(p)
	s.local = newHoldings(namespace.Wrap(p.Store(), ds.NewKey("registry")), p.Pins())
	var err error
	if s.projects, err = manifests.NewCache(s.deployments, loadProject); err != nil {
		s.Close()
		return fmt.Errorf("registry: %w", err)
	}
	if s.blocks, err = blocksOf(p); err != nil {
		s.Close()
		return err
	}
	s.watches = protocolcache.NewServer(protocolcache.DefaultLimits, nil)
	db, err := raftsql.Open(ctx, raftsql.Config{
		Root: h.Root(), Name: client.Descriptor.Name, Protocol: client.Protocol,
		Groups: groups, Node: p, Changes: told{s.changed, s.watches},
	})
	if err != nil {
		s.Close()
		return fmt.Errorf("registry: %w", err)
	}
	s.db, s.index = db, &index{db: db}
	if s.server, err = rpc.Listen(ctx, p.Host(), client.Protocol, s.mount()); err != nil {
		s.Close()
		return fmt.Errorf("registry: listen on %s: %w", client.Protocol, err)
	}
	h.Serve(client.Protocol, s)
	s.wg.Add(2)
	go s.repairs()
	go s.tidies()
	return nil
}

func (s *server) mount() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle(registryv1connect.NewRegistryServiceHandler(handler{s}, codec.Option()))
	s.db.Mount(mux)
	return mux
}

// Close stops serving and closes what Start opened.
func (s *server) Close() error {
	s.lifecycle.Lock()
	if s.closed {
		s.lifecycle.Unlock()
		return nil
	}
	s.closed = true
	s.lifecycle.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
	var errs []error
	if s.server != nil {
		errs = append(errs, s.server.Close())
	}
	if s.db != nil {
		errs = append(errs, s.db.Close())
	}
	if s.reach != nil {
		errs = append(errs, s.reach.Close())
	}
	if s.region != nil {
		errs = append(errs, s.region.Close())
	}
	if s.deployments != nil {
		errs = append(errs, s.deployments.Close())
	}
	if s.watches != nil {
		s.watches.Close()
	}
	return errors.Join(errs...)
}

func (s *server) closing() error {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	if s.closed {
		return errClosed
	}
	return nil
}

// pin holds root's blocks on the node, and keeps a repair here from letting root go,
// until the release it returns.
func (s *server) pin(root cid.Cid) func() {
	held := s.blocks.pins.Hold(root, peer.Tree)
	s.pinMu.Lock()
	s.pinned[root]++
	s.pinMu.Unlock()
	return func() {
		s.pinMu.Lock()
		if s.pinned[root]--; s.pinned[root] == 0 {
			delete(s.pinned, root)
		}
		s.pinMu.Unlock()
		held.Release()
	}
}

// signal is told of each change to the index, on every node: it wakes the repair
// and every keep waiting on its holders.
type signal struct {
	mu   sync.Mutex
	now  chan struct{}
	wake chan struct{}
}

var _ raftsql.Changes = (*signal)(nil)

// told is every one told of a change to the index.
type told []raftsql.Changes

func (t told) Changed(key string) {
	for _, c := range t {
		c.Changed(key)
	}
}

func (t told) Reset() {
	for _, c := range t {
		c.Reset()
	}
}

func newSignal() *signal {
	return &signal{now: make(chan struct{}), wake: make(chan struct{}, 1)}
}

func (s *signal) Changed(string) { s.fire() }
func (s *signal) Reset()         { s.fire() }

func (s *signal) fire() {
	s.mu.Lock()
	close(s.now)
	s.now = make(chan struct{})
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// next is closed at the next change.
func (s *signal) next() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}
