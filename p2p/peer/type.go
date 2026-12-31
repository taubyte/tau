package peer

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ipfs/go-cid"
	crypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/taubyte/tau/p2p/protobook"
	"github.com/taubyte/tau/utils/fs/dir"

	"github.com/ipfs/go-datastore"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/config"
	"github.com/libp2p/go-libp2p/core/discovery"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	routing "github.com/libp2p/go-libp2p/core/routing"
)

type BootstrapParams struct {
	Enable bool
	Peers  []peer.AddrInfo
}

type Node interface {
	Close()
	Context() context.Context
	// DAG is the node's blocks, exchanged over the node's one bitswap, made on first
	// use. Every scope of the node reads and writes the same blocks: what keeps a
	// block is a pin (Pins), and only the node's collector deletes one.
	DAG() (*DAGService, error)
	// Pins is what this node, or this scope of it, keeps of the node's blocks.
	Pins() Pins
	// Rotted deletes c if the block held under it no longer hashes to it, and says
	// so: a pin keeping it then fetches it again.
	Rotted(ctx context.Context, c cid.Cid) (bool, error)
	// Collect deletes every block of the node no pin keeps, now.
	Collect(ctx context.Context) (Collected, error)
	Discovery() discovery.Discovery
	Done() <-chan struct{}
	ID() peer.ID
	Messaging() *pubsub.PubSub
	NewChildContextWithCancel() (context.Context, context.CancelFunc)
	NewFolder(name string) (dir.Directory, error)
	NewPubSubKeepAlive(ctx context.Context, cancel context.CancelFunc, name string) error
	Host() host.Host
	Peering() PeeringService
	Ping(ctx context.Context, pid string, count int) (int, time.Duration, error)
	PubSubPublish(ctx context.Context, name string, data []byte) error
	PubSubSubscribe(name string, handler PubSubConsumerHandler, err_handler PubSubConsumerErrorHandler) error
	PubSubSubscribeContext(ctx context.Context, name string, handler PubSubConsumerHandler, err_handler PubSubConsumerErrorHandler) error
	PubSubSubscribeToTopic(topic *pubsub.Topic, handler PubSubConsumerHandler, err_handler PubSubConsumerErrorHandler) error
	SimpleAddrsFactory(announce []string, override bool) config.Option
	Store() datastore.Batching
	WaitForSwarm(timeout time.Duration) error

	// Scope is the node as one thing running on it sees it: the node's host, gossip,
	// routing and blocks, with a Store of its own and pins in its own name.
	Scope(name string) (Node, error)

	// Keep is the value the node keeps under key, v when it keeps none yet: what a
	// package shares between its users on one node lives with the node, not the
	// process.
	Keep(key, v any) any
}

type node struct {
	ctx                 context.Context
	ctx_cancel          context.CancelFunc
	ephemeral_repo_path bool
	repo_path           string
	store               datastore.Batching
	key                 crypto.PrivKey
	id                  peer.ID
	host                host.Host
	self                host.Host
	book                *protobook.Keeper
	dht                 routing.Routing
	drouter             discovery.Discovery
	messaging           *pubsub.PubSub
	dag                 lazyDAG
	pins                pinning
	// collecting is the collector's loop, waited for before the DAG it reads closes.
	collecting sync.WaitGroup
	peering    PeeringService
	// mocknet is the network a mock node was made on, nil for a real one.
	mocknet *Mocknet

	topicsMutex sync.RWMutex
	topics      map[string]*pubsub.Topic
	closed      atomic.Bool

	scopesMu sync.Mutex
	scopes   map[string]*scope
	cache    *pebble.Cache

	kept sync.Map
}

func (p *node) Keep(key, v any) any {
	kept, _ := p.kept.LoadOrStore(key, v)
	return kept
}

// Kept is the *T n keeps under key, a zero T the first time it is asked for.
func Kept[T any](n Node, key any) *T {
	var zero T
	return n.Keep(key, &zero).(*T)
}

func (p *node) ID() peer.ID {
	return p.id
}

func (p *node) Peering() PeeringService {
	return p.peering
}

// Host is the node's libp2p host, able to reach its own protocols (rpc.Self).
func (p *node) Host() host.Host {
	return p.self
}

func (p *node) Messaging() *(pubsub.PubSub) {
	return p.messaging
}

func (p *node) Store() datastore.Batching {
	return p.store
}

func (p *node) DAG() (*DAGService, error) {
	if p.closed.Load() {
		return nil, errorClosed
	}
	return p.dag.open(p.ctx, p.store, p.host, p.dht, "")
}

// nodeOwner is whose pins the node's own are, as against a scope's.
const nodeOwner = "node"

func (p *node) Pins() Pins { return Pins{p: &p.pins, owner: nodeOwner} }

func (p *node) Rotted(ctx context.Context, c cid.Cid) (bool, error) {
	dag, err := p.DAG()
	if err != nil {
		return false, err
	}
	return p.pins.rotted(ctx, dag, c)
}

// Collect deletes every block of the node no pin keeps.
func (p *node) Collect(ctx context.Context) (Collected, error) {
	dag, err := p.DAG()
	if err != nil {
		return Collected{}, err
	}
	return p.pins.collect(ctx, dag)
}

func (p *node) Discovery() discovery.Discovery {
	return p.drouter
}

func (p *node) Context() context.Context {
	return p.ctx
}

type PeeringService interface {
	Start() error
	Stop() error
	AddPeer(peer.AddrInfo)
	RemovePeer(peer.ID)
}
