// Package servicetest is an instance for a test to run services on, as a node runs
// them: a peer on a mock network, a directory, a config section per service, raft
// groups timed for nodes one process apart, and libp2p discovery of what the other
// instances serve.
package servicetest

import (
	"slices"
	"sync"
	"testing"
	"time"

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
	f := &finder{node: p, by: map[protocol.ID]*discovery.Discovery{}}
	t.Cleanup(f.close)
	in := &Instance{Node: p, root: t.TempDir(), config: map[string]func(any) error{}}
	in.Served = service.NewServed(p.Host(), f, rpc.Retry{For: 50 * time.Millisecond})
	in.running = []service.Running{{Service: groups{p}}}
	return in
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

// As is this instance as the service called name sees it.
func As(in *Instance, name string) service.Host { return host{in, name} }

type host struct {
	*Instance
	name string
}

func (h host) Peer() taupeer.Node { return h.Node }
func (h host) Root() string       { return h.root }
func (host) Cloud() string        { return "servicetest" }
func (host) Region() string       { return "" }
func (host) Now() time.Time       { return time.Now() }

func (h host) Running() []service.Running {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.running)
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

// groups opens real raft groups on the instance's peer.
type groups struct{ node taupeer.Node }

func (g groups) Group(namespace string, opts ...raft.Option) (raft.Cluster, error) {
	return raft.New(g.node, namespace, append(raftTiming.Options(), opts...)...)
}

// finder finds what other instances serve by libp2p discovery: identify, for the
// peers this one is connected to.
type finder struct {
	node taupeer.Node
	mu   sync.Mutex
	by   map[protocol.ID]*discovery.Discovery
}

func (f *finder) Find(id protocol.ID) discovery.Resolver {
	f.mu.Lock()
	defer f.mu.Unlock()
	if d, ok := f.by[id]; ok {
		return d
	}
	d, err := discovery.New(f.node.Context(), f.node.Host(), id)
	if err != nil {
		return discovery.Static()
	}
	f.by[id] = d
	return d
}

func (f *finder) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.by {
		d.Close()
	}
}
