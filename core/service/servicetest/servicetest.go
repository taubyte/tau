// Package servicetest is an instance for a test to run services on, as a node runs
// them: a peer on a mock network, a directory, a config section per service, raft
// groups timed for nodes one process apart, and libp2p discovery of what the other
// instances serve.
package servicetest

import (
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/raft"
)

// raftTiming is raft timed for nodes one process apart.
var raftTiming = raft.Timing{
	Timeouts: raft.TimeoutConfig{
		HeartbeatTimeout:   50 * time.Millisecond,
		ElectionTimeout:    50 * time.Millisecond,
		CommitTimeout:      25 * time.Millisecond,
		LeaderLeaseTimeout: 25 * time.Millisecond,
		SnapshotInterval:   time.Minute,
		SnapshotThreshold:  1000,
	},
	BootstrapTimeout: 200 * time.Millisecond,
}

// Instance is one node of a test.
type Instance struct {
	taupeer.Node
	*service.Served
	root string

	mu      sync.Mutex
	config  map[string]func(into any) error
	running []service.Running
	taken   *genesis.File
}

// New is an instance on mn, connected to every instance in others.
func New(t testing.TB, mn *taupeer.Mocknet, others ...*Instance) *Instance {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	require.NoError(t, mn.LinkAll())
	for _, o := range others {
		require.NoError(t, p.Host().Connect(t.Context(), o.Host().Peerstore().PeerInfo(o.ID())))
	}
	in := &Instance{Node: p, Served: &service.Served{}, root: t.TempDir(), config: map[string]func(any) error{}}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	return in
}

// ReachFor is how long a caller that must get through waits for a service it cannot
// reach yet, as a node's own budget does: past the longest cut a fault profile makes
// and the interval discovery doubts a node whose connection was lost, so a partition
// that heals is waited out rather than answered as no node known.
const ReachFor = 3 * time.Second

// Reaching is node, every client on it waiting ReachFor for what it cannot reach yet
// in place of the moment an instance waits.
func Reaching[N rpc.Keeper](node N) N {
	rpc.SetRetry(node, rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: ReachFor})
	return node
}

// Finds waits until from's discovery finds each of at serving id.
func Finds(t testing.TB, from taupeer.Node, id protocol.ID, at ...libp2ppeer.ID) {
	t.Helper()
	require.Eventually(t, func() bool {
		known := discovery.Find(from, id).Known()
		for _, p := range at {
			if !slices.Contains(known, p) {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "%s never found %v serving %s", from.ID(), at, id)
}

// Rejoined waits until from is connected to each of nodes that serves id, and its
// discovery finds each of them serving it: what from has once a fault between them
// has passed, discovery's doubt of a node it lost to the fault included.
func Rejoined(t testing.TB, from *Instance, id protocol.ID, nodes ...*Instance) {
	t.Helper()
	var at []libp2ppeer.ID
	for _, n := range nodes {
		if n.ID() != from.ID() && slices.Contains(n.Host().Mux().Protocols(), id) {
			at = append(at, n.ID())
		}
	}
	require.Eventually(t, func() bool {
		known := discovery.Find(from, id).Known()
		for _, p := range at {
			if from.Host().Network().Connectedness(p) != network.Connected || !slices.Contains(known, p) {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "%s never found %v serving %s again", from.ID(), at, id)
}

// Told waits until each of nodes knows every protocol each other one serves.
// identify drops the pushes past a burst from one subnet, and every mock peer
// shares one, so nodes that met before they served may never tell each other.
// Told reconnects such a pair, a second apart for as long as it is untold:
// identify's answer on a new connection is not limited, but it comes from a
// snapshot identify refreshes on its own goroutine, which a node that has just
// started serving may not have taken yet.
func Told(t testing.TB, nodes ...taupeer.Node) {
	t.Helper()
	reconnected := map[[2]int]time.Time{}
	require.Eventually(t, func() bool {
		told := true
		for i, a := range nodes {
			for j := i + 1; j < len(nodes); j++ {
				b := nodes[j]
				if knows(a, b) && knows(b, a) {
					continue
				}
				told = false
				if pair := [2]int{i, j}; time.Since(reconnected[pair]) >= time.Second {
					reconnected[pair] = time.Now()
					a.Host().Network().ClosePeer(b.ID())
					a.Host().Connect(t.Context(), b.Host().Peerstore().PeerInfo(b.ID()))
				}
			}
		}
		return told
	}, 10*time.Second, 10*time.Millisecond, "a node was never told what another serves")
}

// knows reports whether a's book lists every protocol b serves.
func knows(a, b taupeer.Node) bool {
	book, err := a.Host().Peerstore().GetProtocols(b.ID())
	if err != nil {
		return false
	}
	for _, id := range b.Host().Mux().Protocols() {
		if !slices.Contains(book, id) {
			return false
		}
	}
	return true
}

// Meet connects from to at on mn, and waits until from's discovery finds at
// serving id.
func Meet(t testing.TB, mn *taupeer.Mocknet, from, at taupeer.Node, id protocol.ID) {
	t.Helper()
	require.NoError(t, mn.LinkAll())
	require.NoError(t, from.Host().Connect(t.Context(), at.Host().Peerstore().PeerInfo(at.ID())))
	Finds(t, from, id, at.ID())
}

// Gone serves id on at, waits until from finds it, then closes at. from's discovery
// names it again once the doubt its disconnect raised has passed, as discovery names
// any node it heard from until the node's addresses age out, and nothing answers
// there. Gone waits for that doubt first: discovery hears of the disconnect a moment
// after it happens, and a node found before then is dropped once it does.
func Gone(t testing.TB, mn *taupeer.Mocknet, from, at taupeer.Node, id protocol.ID) {
	t.Helper()
	srv, err := rpc.Listen(t.Context(), at.Host(), id, http.NotFoundHandler())
	require.NoError(t, err)
	Meet(t, mn, from, at, id)
	at.Close()
	srv.Close()
	require.Eventually(t, func() bool {
		return !slices.Contains(discovery.Find(from, id).Known(), at.ID())
	}, 10*time.Second, time.Millisecond, "%s never doubted %s after it closed", from.ID(), at.ID())
	Finds(t, from, id, at.ID())
}

// Configure gives the service called name its config section.
func (in *Instance) Configure(name string, section func(into any) error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.config[name] = section
}

// Carry gives the instance a part every service on it shares, as a node carries the
// catalog of the cloud's services and its databases.
func (in *Instance) Carry(part any) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.running = append(in.running, service.Running{Service: part})
}

// Root is the instance's directory.
func (in *Instance) Root() string { return in.root }

// For is this instance as the service called name is made on it. A genesis.yaml in
// the instance's directory is taken first, as a node takes it: read, removed once
// the service starts, and given to this service and every later one.
func (in *Instance) For(t testing.TB, name string) service.Host {
	t.Helper()
	taken, err := genesis.Take(in.root)
	require.NoError(t, err)
	if taken != nil {
		in.mu.Lock()
		in.running = append(in.running, service.Running{Service: taken})
		in.taken = taken
		in.mu.Unlock()
	}
	return As(in, name)
}

// Start starts s, made on what For answered for name, as the service called
// name, and closes it when the test ends.
func (in *Instance) Start(t testing.TB, name string, s service.Service) {
	t.Helper()
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	in.mu.Lock()
	taken := in.taken
	in.taken = nil
	in.mu.Unlock()
	if taken != nil {
		require.NoError(t, taken.Remove())
	}
	in.mu.Lock()
	in.running = append(in.running, service.Running{Name: name, Service: s})
	in.mu.Unlock()
}

// As is this instance as the service called name sees it: the peer's scope for name,
// as a node gives each service its own.
func As(in *Instance, name string) service.Host {
	scope, err := in.Node.Scope(name)
	if err != nil {
		panic(fmt.Sprintf("servicetest: %s's scope of the instance: %v", name, err))
	}
	return host{Instance: in, name: name, scope: scope}
}

type host struct {
	*Instance
	name  string
	scope taupeer.Node
}

func (h host) Peer() taupeer.Node { return h.scope }
func (h host) Root() string       { return h.root }
func (host) Cloud() string        { return "servicetest" }
func (host) Region() string       { return "" }
func (host) Now() time.Time       { return time.Now() }

// Running is the service's own raft groups, then what runs on the instance.
func (h host) Running() []service.Running {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]service.Running{{Service: groups{h.scope}}}, h.running...)
}

func (h host) Config(into any) error {
	h.mu.Lock()
	section := h.config[h.name]
	h.mu.Unlock()
	if section == nil {
		return nil
	}
	return section(into)
}

// groups opens real raft groups on a service's scope of the instance's peer.
type groups struct{ node taupeer.Node }

func (g groups) Group(namespace string, opts ...raft.Option) (raft.Cluster, error) {
	return raft.New(g.node, namespace, append(raftTiming.Options(), opts...)...)
}
