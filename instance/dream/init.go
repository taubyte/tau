// Package dream runs a fleet of whole v2 nodes inside one process, v2's end-to-end
// harness. Per-service dream registrations prove a service; this proves the
// composition (a worker finding manifests it does not run, a gateway routing to a
// worker elsewhere). A cloud is N nodes, each on its own libp2p peer meshed on
// loopback (p2p/mesh), running the services its Config names.
package dream

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/taubyte/tau/services/builder"

	"github.com/taubyte/tau/pkg/containers"

	auth "github.com/taubyte/tau/services/auth"

	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/dns"
	keyring "github.com/taubyte/tau/services/keyring/client"
	"github.com/taubyte/tau/services/plm/jobs"

	"github.com/taubyte/tau/instance"
	"github.com/taubyte/tau/p2p/mesh"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/sectls"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/raft"
)

// Node is the cloud's node running on a peer, for a test that has its id.
func (u *Cloud) Node(peerID string) (*Node, bool) {
	u.runningMu.Lock()
	defer u.runningMu.Unlock()
	n, ok := u.running[peerID]
	return n, ok
}

// ran records n as the node on peerID, and d what dream serves of it, until closing
// it forgets both and closes d.
func (u *Cloud) ran(peerID string, n *Node, d *doors) io.Closer {
	u.runningMu.Lock()
	defer u.runningMu.Unlock()
	if u.running == nil {
		u.running, u.doors = map[string]*Node{}, map[string]*doors{}
	}
	u.running[peerID], u.doors[peerID] = n, d
	return forgotten{u: u, id: peerID}
}

// forgotten takes a closed node out of its cloud.
type forgotten struct {
	u  *Cloud
	id string
}

func (f forgotten) Close() error {
	f.u.runningMu.Lock()
	d := f.u.doors[f.id]
	delete(f.u.running, f.id)
	delete(f.u.doors, f.id)
	f.u.runningMu.Unlock()
	if d != nil {
		return d.Close()
	}
	return nil
}

// Dream's raft timeouts. raft.DefaultTimeoutConfig is sized for distant nodes; in
// a loopback cloud voters find each other within one 200ms discovery poll and
// would otherwise sit out a 30s bootstrap window. Production keeps the default
// (instance/boot/boot.go). Each number is a measured floor times the default's own
// ratio; discovery measured p50 0.2s, p90 0.4s, worst 3.2s.
const (
	// dreamBootstrapTimeout is the window raft.New waits for peers before deciding who
	// founds the group. A node seeing peers only after 0.8x of it joins late (slower,
	// still correct; 4s vs the worst 3.2s measured). Only a cloud where every node is
	// late founds nothing, and at least one node always saw a peer within 0.8s (5x). A
	// wider window would add its full length to most tests.
	dreamBootstrapTimeout = 5 * time.Second

	// dreamHeartbeat is how long a leaderless follower waits before standing; the first
	// election after bootstrap runs it out (1x-2x randomised). Its floor is one cold
	// RPC (pkg/raft's 1s minTransportTimeout); 2s is twice that.
	dreamHeartbeat = 2 * time.Second

	// dreamBuildTimeout is the longest one of a cloud's builds may take, and so how
	// long plm waits before it runs again a build whose builder the network lost:
	// the slowest corpus build on a loaded host is a few minutes.
	dreamBuildTimeout = 15 * time.Minute
)

// dreamTimeouts is DefaultTimeoutConfig's shape at dream's scale: election twice
// heartbeat, commit and lease equal to it (hashicorp rejects a lease above the
// heartbeat). Snapshot settings are the default's.
var dreamTimeouts = raft.TimeoutConfig{
	HeartbeatTimeout:   dreamHeartbeat,
	ElectionTimeout:    2 * dreamHeartbeat,
	CommitTimeout:      dreamHeartbeat,
	LeaderLeaseTimeout: dreamHeartbeat,
	SnapshotInterval:   raft.DefaultTimeoutConfig.SnapshotInterval,
	SnapshotThreshold:  raft.DefaultTimeoutConfig.SnapshotThreshold,
}

// Config is the shape of a cloud: how many nodes, and what each runs.
type Config struct {
	// Services each node runs. None named means all of them, which is what
	// node.Config already says an empty list means.
	Services []string

	// Copies is how many nodes. Zero is one.
	Copies int

	// Container is the daemon nodes run container workloads on (containers.Docker or
	// containers.Containerd). None unless asked: without one a node runs wasm and
	// static sites and refuses container workloads by name.
	Container string

	// Shipping is the services every node is handed, Services naming which run.
	// Nil is Shipped: every service tau ships.
	Shipping Shipping

	// Options are added to every node's own.
	Options []instance.Option

	// Configure, when set, adjusts node index's config after the cloud has
	// filled it — the way a fleet gives different machines different roles,
	// such as build on one node and a builder on another (a node
	// refuses to run both).
	Configure func(index int, c *instance.Config)

	// Genesis is what each of the cloud's own services finds in the genesis.yaml
	// every node's first boot takes, by service and then by name: an admin's
	// password hash for auth, a domain key an operator brings for cm.
	Genesis map[string]map[string]string

	// Listen is where the cloud answers DreamService (rpc.go), "127.0.0.1:0"
	// for a port of the kernel's choosing. Empty answers it nowhere.
	Listen string

	// Region is the region this dream cloud is. Empty is one unnamed region.
	Region string

	// Settings, when set, are the region's, answered by cm's mocked version wherever
	// the cloud runs cm.
	Settings *cm.Region
}

// removed is a directory a cloud deletes when it closes.
type removed string

func (d removed) Close() error { return os.RemoveAll(string(d)) }

// Cloud is a running fleet of nodes.
type Cloud struct {
	mesh *mesh.Mesh
	pids []string
	// mirror is where its builders clone from (Commit).
	mirror string

	// buildsMu guards builds, how the cloud builds (builds.go), settled on first
	// use, and visitor, its own peer, which calls its services from beside them.
	buildsMu sync.Mutex
	builds   builds
	visitor  peer.Node

	rpc *served

	// running is the node on each peer, by peer id, and doors what dream serves of
	// its public services.
	runningMu sync.Mutex
	running   map[string]*Node
	doors     map[string]*doors
}

// Start runs a cloud of cfg.Copies nodes, one after another, each meshed
// with the ones before it. A node that fails to start closes whatever was
// already running and is the error.
func Start(ctx context.Context, name string, cfg Config) (*Cloud, error) {
	m, err := mesh.New(ctx, name)
	if err != nil {
		return nil, err
	}

	// THE CLOUD'S GENESIS.YAML, one per cloud, as spore-drive makes one: every node
	// finds it on its first boot, its keyring keeps the genesis key, its services
	// what the file carries for them, and the file goes. The cloud's own services
	// mint their keys themselves.
	genesisKey, err := keyring.GenerateGenesis()
	if err != nil {
		m.Close()
		return nil, err
	}
	first := genesis.File{Key: genesisKey, Secrets: cfg.Genesis}

	mirror, err := os.MkdirTemp("", "tau-mirror-")
	if err != nil {
		m.Close()
		return nil, err
	}
	m.OnClose(removed(mirror))

	u := &Cloud{mesh: m, mirror: mirror}
	copies := max(cfg.Copies, 1)
	for index := range copies {
		p, err := m.Add(func(p peer.Node) error { return create(u, m, p, cfg, index, first, mirror) })
		if err != nil {
			u.Close()
			return nil, fmt.Errorf("dream: node %d: %w", index, err)
		}
		u.pids = append(u.pids, p.ID().String())
	}
	if cfg.Listen != "" {
		if err := u.serve(cfg.Listen); err != nil {
			u.Close()
			return nil, fmt.Errorf("dream: answering DreamService: %w", err)
		}
	}
	return u, nil
}

// Name is the cloud's name, which is also the cloud its nodes are in.
func (u *Cloud) Name() string { return u.mesh.Name() }

// Pids are the nodes' peer ids, in the order they started.
func (u *Cloud) Pids() []string { return append([]string(nil), u.pids...) }

// Peers are the nodes' libp2p peers, in the order they started.
func (u *Cloud) Peers() []peer.Node { return u.mesh.Peers() }

// CA is the cloud's own CA, random per cloud: a peer from outside
// joins with a certificate from it, issued for the cloud's name.
func (u *Cloud) CA() *sectls.CA { return u.mesh.CA() }

// Close stops answering DreamService, then how it builds, then every node, then
// their peers.
func (u *Cloud) Close() {
	if u.rpc != nil {
		u.rpc.Close()
		u.rpc = nil
	}
	u.buildsMu.Lock()
	if u.builds != nil {
		u.builds.Close()
		u.builds = nil
	}
	u.buildsMu.Unlock()
	u.mesh.Close()
}

func create(u *Cloud, m *mesh.Mesh, p peer.Node, cfg Config, index int, first genesis.File, mirror string) error {
	ctx := m.Context()
	h := p.Host()

	// A DIRECTORY PER PEER, so two nodes in one cloud do not share a volume
	// by accident — which would make a test of "the bytes moved" pass without
	// anything moving.
	root, err := os.MkdirTemp("", "tau-node-"+h.ID().ShortString()+"-")
	if err != nil {
		return err
	}

	// Every node takes an ephemeral loopback DNS port: :53 needs privileges, would
	// answer for the developer's own resolver, and two nodes cannot share one.
	nodeConfig := instance.Config{
		Services:  append([]string(nil), cfg.Services...),
		Cloud:     m.Name(),
		Container: containers.Declared{Backend: cfg.Container},
		Region:    cfg.Region,
	}
	// A cloud is one developer's cloud, so sign-up is open.
	nodeConfig.Sections = map[string]any{service.Auth: auth.Config{SignUp: auth.SignUpOpen}}
	// A development cloud serves declared zones unproven and clones from its mirror,
	// where a linked folder is committed: it builds what it runs, as any cloud does.
	nodeConfig.Sections[service.Builder] = builder.Config{
		Mirror: "file://" + mirror, Domains: builder.Domains{Trusted: true},
	}
	// A RUN THE NETWORK LOST is run again once its claim lapses, after the longest a
	// build may take: a cloud's builds are minutes, not plm's hour.
	nodeConfig.Sections[service.PLM] = jobs.Config{BuildTimeout: dreamBuildTimeout}
	if cfg.Configure != nil {
		cfg.Configure(index, &nodeConfig)
	}
	if section, _ := nodeConfig.Sections[service.DNS].(dns.Config); section.Listen == "" {
		section.Listen = "127.0.0.1:0"
		nodeConfig.Sections[service.DNS] = section
	}

	// THE CLOUD'S OWN DIRECTORY, so a volume in a dream is a volume: a real
	// directory, checkpointed and restored the way it is on a machine; and raft
	// timed for nodes one process apart.
	nodeConfig.Root = root
	nodeConfig.Raft = raft.Timing{Timeouts: dreamTimeouts, BootstrapTimeout: dreamBootstrapTimeout}
	if err := first.Write(filepath.Join(root, genesis.Name)); err != nil {
		os.RemoveAll(root)
		return err
	}

	shipping := cfg.Shipping
	if shipping == nil {
		shipping = Shipped{}
	}
	handed := shipping.Hand()
	var ships service.Shipped = handed
	// THE REGION'S SETTINGS, WHEN GIVEN, ARE ANSWERED BY CM'S MOCKED VERSION, made in
	// cm's place: wherever this cloud runs cm, the mock runs, found through discovery.
	if cfg.Settings != nil {
		ships = mockingCM{Shipped: handed, mock: cmmock.New(*cfg.Settings)}
	}
	made, err := instance.New(p, nodeConfig, ships, cfg.Options...)
	if err != nil {
		os.RemoveAll(root)
		return err
	}
	n := &Node{Instance: made, handed: handed}
	if err := n.Start(ctx); err != nil {
		n.Close()
		os.RemoveAll(root)
		return err
	}
	d, err := serveDoors(n.Instance)
	if err != nil {
		n.Close()
		os.RemoveAll(root)
		return err
	}

	m.OnClose(closer{forget: u.ran(h.ID().String(), n, d), node: n, root: root})
	return nil
}

type closer struct {
	forget io.Closer
	node   *Node
	root   string
}

func (c closer) Close() error {
	c.forget.Close()
	err := c.node.Close()
	if c.root != "" {
		os.RemoveAll(c.root)
	}
	return err
}

// mockingCM is what is shipped with the mock in cm's place, described as the mock
// describes itself.
type mockingCM struct {
	service.Shipped
	mock *cmmock.CM
}

func (m mockingCM) Descriptors() []service.Descriptor {
	out := m.Shipped.Descriptors()
	for i, d := range out {
		if d.Name == service.CM {
			out[i] = cmmock.Descriptor
		}
	}
	return out
}

func (m mockingCM) New(name string, h service.Host) (service.Service, error) {
	if name == service.CM {
		return m.mock.On(h), nil
	}
	return m.Shipped.New(name, h)
}
