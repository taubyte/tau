package worker

import (
	"context"
	"errors"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/containers/gc"
	"github.com/taubyte/tau/pkg/invoke"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	keyring "github.com/taubyte/tau/services/keyring/client"
	"github.com/taubyte/tau/services/keyring/keyringtest"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
	primitives "github.com/taubyte/tau/services/primitives/client"
	"github.com/taubyte/tau/services/primitives/primitivestest"
	registry "github.com/taubyte/tau/services/registry/client"
	"github.com/taubyte/tau/services/registry/registrytest"
	vault "github.com/taubyte/tau/services/vault/client"
	"github.com/taubyte/tau/services/vault/vaulttest"
	"github.com/taubyte/tau/services/worker/engine"
)

// A worker is tested on a test host, with the real services it reaches — the
// manifests, the vault and the primitives service — each on a node of its own,
// found by discovery as in a cloud, and with fake resources: an in-memory kvdb and
// a recording tier.

// The services a test's cloud runs, as a node's config names them: the worker on
// the node under test, every other on a node of its own.
const (
	Manifests  = "manifests"
	Keyring    = "keyring"
	Vault      = "vault"
	Primitives = "primitives"
	Registry   = "registry"
	Worker     = "worker"
)

// Config is what a test's node runs and how.
type Config struct {
	Services []string
	// Root is the node's own directory; NoRoot is a node with none.
	Root      string
	NoRoot    bool
	Worker    engine.Config
	Container containers.Declared
	Sections  map[string]any
}

func (c Config) runs(name string) bool {
	for _, s := range c.Services {
		if s == name {
			return true
		}
	}
	return false
}

// Option is what whoever composes a test's node hands it.
type Option func(*options)

type options struct {
	runtimes []invoke.Runtime
	built    bool
	factory  opensDatabases
	now      func() time.Time
	daemon   gc.Backend
	claims   time.Duration
}

// byHand is a node whose own dispatcher does not come round while a test runs, for
// a test that drives the dispatcher's cycles itself and counts what one did: the
// node's would claim from the same queue and deliver to the same workload.
func byHand() Option { return func(o *options) { o.claims = time.Hour } }

// withDaemon is the daemon the node's container tier runs on, as far as a sweep of
// its images reaches it.
func withDaemon(d gc.Backend) Option { return func(o *options) { o.daemon = d } }

// WithRuntimes are the tiers the node was given.
func WithRuntimes(rts ...invoke.Runtime) Option {
	return func(o *options) { o.runtimes = append(o.runtimes, rts...) }
}

// withoutTiers is a node handed no tier at all.
func withoutTiers() Option { return func(o *options) { o.runtimes = nil } }

// prebuilt is the artifact lookup of a cloud that has built everything.
func prebuilt() Option {
	return func(o *options) { o.built = true }
}

// withKVDB opens the node's databases from a double a test can see into.
func withKVDB(f opensDatabases) Option { return func(o *options) { o.factory = f } }

// WithClock is the node's clock.
func WithClock(now func() time.Time) Option { return func(o *options) { o.now = now } }

// node is a worker started on a test host, with the services it reaches on nodes of
// their own. Its Service is unstarted when the config does not run a worker.
type node struct {
	*Service
	host      *testHost
	manifests *manifeststest.Register

	net *peer.Mocknet
	// cloud is every node of the test's cloud, the worker's first.
	cloud []libp2ppeer.ID
	// advising is the placement findsItself served, which n asks where work runs.
	advising *placementtest.Placement
}

// faults is how many faults the network has made between any two of the cloud's
// nodes. It only grows.
func (n *node) faults() uint64 {
	var made uint64
	for i, a := range n.cloud {
		for _, b := range n.cloud[i+1:] {
			made += n.net.Faulted(a, b)
		}
	}
	return made
}

// joins counts a node a test started beside the cloud as one of it.
func (n *node) joins(id libp2ppeer.ID) { n.cloud = append(n.cloud, id) }

// span is the network between the cloud's nodes from when it was read: a step whose
// exact outcome needs every call between them carried intact reads one before the
// step and asks it after.
type span struct {
	n    *node
	from uint64
}

func (n *node) span() span { return span{n: n, from: n.faults()} }

// intact reports whether the network has made no fault between the cloud's nodes
// since the span was read.
func (s span) intact() bool { return s.n.faults() == s.from }

// maxRuns is how many runs of a step untilIntact makes before it fails.
const maxRuns = 20

// untilIntact runs a test's step until a run is carried intact, each run a subtest
// with a network and a cloud of its own, so each draws its own faults. A run asserts
// what its contract promises whatever the network did, and reports whether its span
// was intact; an intact run has also asserted what needs the network to have carried
// every call.
func untilIntact(t *testing.T, run func(t *testing.T, mn *peer.Mocknet) bool) {
	t.Helper()
	for i := 1; i <= maxRuns; i++ {
		var intact bool
		if !t.Run("run "+strconv.Itoa(i), func(t *testing.T) { intact = run(t, peertest.Net(t)) }) || intact {
			return
		}
	}
	t.Fatalf("none of %d runs was carried intact", maxRuns)
}

// readIntact is read's answer off a read the network carried intact between the
// cloud's nodes, read again while one is not.
func readIntact[T any](t *testing.T, n *node, read func() T) T {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		s := n.span()
		v := read()
		if s.intact() {
			return v
		}
	}
	t.Fatal("no read was carried intact")
	var none T
	return none
}

// Manifests is the manifests the worker reads, as a build publishes to it.
func (n *node) Manifests() *manifeststest.Register { return n.manifests }

// Primitives is the primitives service the worker sends to, as a client reaches it.
func (n *node) Primitives(t *testing.T) *primitives.Remote {
	t.Helper()
	c := primitives.New(n.host.Node)
	t.Cleanup(func() { c.Close() })
	r, err := c.Now(t.Context())
	require.NoError(t, err)
	return r
}

// makeNode starts the services cfg names, each on a node of its own in a node's
// order, then the worker on a fresh peer that finds them; each closes with the test.
// The worker's databases are a double the test can see into.
func makeNode(t *testing.T, mn *peer.Mocknet, cfg Config, opts ...Option) (*node, host.Host, *memFactory) {
	t.Helper()
	n, factory, err := startNode(t, mn, cfg, opts...)
	require.NoError(t, err)
	return n, n.host.Peer().Host(), factory
}

// startNode is makeNode, saying why the worker would not start.
func startNode(t *testing.T, mn *peer.Mocknet, cfg Config, opts ...Option) (*node, *memFactory, error) {
	t.Helper()
	factory := &memFactory{}
	o := options{factory: factory, runtimes: []invoke.Runtime{&tier{name: "oci"}}}
	for _, apply := range opts {
		apply(&o)
	}
	if cfg.Root == "" && !cfg.NoRoot {
		cfg.Root = t.TempDir()
	}
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	h := &testHost{
		Node: p, root: cfg.Root, now: o.now, cfg: cfg,
		Served: &service.Served{},
	}
	servicetest.Reaching(p)
	h.provide("", databases{o.factory})
	n := &node{host: h, net: mn, cloud: []libp2ppeer.ID{p.ID()}}
	var cloud []*servicetest.Instance
	if cfg.runs(Manifests) {
		in := servicetest.New(t, mn)
		n.joins(in.ID())
		n.manifests = manifeststest.Serve(t, in)
		servicetest.Meet(t, mn, p, in.Node, manifests.Protocol)
		cloud = append(cloud, in)
	}
	var ring *servicetest.Instance
	if cfg.runs(Keyring) {
		ring = servicetest.New(t, mn, cloud...)
		n.joins(ring.ID())
		keyringtest.Serve(t, ring).Ringed(t)
		cloud = append(cloud, ring)
	}
	if cfg.runs(Vault) {
		in := servicetest.New(t, mn, cloud...)
		n.joins(in.ID())
		if ring != nil {
			servicetest.Finds(t, in, keyring.Protocol, ring.ID())
		}
		vaulttest.Real(t, in)
		servicetest.Meet(t, mn, p, in.Node, vault.Protocol)
		cloud = append(cloud, in)
	}
	if cfg.runs(Primitives) {
		in := servicetest.New(t, mn, cloud...)
		n.joins(in.ID())
		if n.manifests != nil {
			servicetest.Finds(t, in, manifests.Protocol, cloud[0].ID())
		}
		primitivestest.Serve(t, in)
		servicetest.Meet(t, mn, p, in.Node, primitives.Protocol)
	}
	if cfg.runs(Registry) {
		// The registry reads the region's settings from a cm beside it.
		in := servicetest.New(t, mn, cloud...)
		n.joins(in.ID())
		in.Start(t, service.CM, cmmock.New(cm.Defaults()).On(in.For(t, service.CM)))
		registrytest.Serve(t, in)
		servicetest.Meet(t, mn, p, in.Node, registry.Protocol)
	}
	var err error
	if n.Service, err = New(h.as(Worker)); err != nil {
		return n, factory, err
	}
	n.given = o.runtimes
	n.daemon = o.daemon
	n.claims = o.claims
	if o.built {
		n.lookup = everythingBuilt{}
	}
	if cfg.runs(Worker) {
		t.Cleanup(func() { n.Service.Close() })
		if err := n.Service.Start(t.Context()); err != nil {
			return n, factory, err
		}
		h.provide(Worker, n.Service)
	}
	return n, factory, nil
}

// testHost is a node as the services on it see it.
type testHost struct {
	peer.Node
	*service.Served
	root string
	now  func() time.Time
	cfg  Config

	mu      sync.Mutex
	running []service.Running
}

func (h *testHost) provide(name string, s any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running = append(h.running, service.Running{Name: name, Service: s})
}

func (h *testHost) as(name string) service.Host { return hostAs{h, name} }

func (h *testHost) Peer() peer.Node { return h.Node }
func (h *testHost) Running() []service.Running {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]service.Running(nil), h.running...)
}
func (h *testHost) Root() string   { return h.root }
func (h *testHost) Cloud() string  { return "worker-test" }
func (h *testHost) Region() string { return "" }
func (h *testHost) Now() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// hostAs is the host as the service named sees it: its own section, beside the
// machine's container tier.
type hostAs struct {
	*testHost
	name string
}

func (h hostAs) Config(into any) error {
	if err := roundTrip(map[string]any{"container": h.cfg.Container}, into); err != nil {
		return err
	}
	if section, ok := h.cfg.Sections[h.name]; ok {
		return roundTrip(section, into)
	}
	if h.name == Worker {
		return roundTrip(h.cfg.Worker, into)
	}
	return nil
}

func roundTrip(from, into any) error {
	raw, err := yaml.Marshal(from)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(raw, into)
}

// databases is the node's databases over a double.
type databases struct{ f opensDatabases }

func (d databases) Database(name string, _ kvdb.Retention) (kvdb.Instance, error) {
	return d.f.New(nil, name, 0)
}
func (databases) Holding(context.Context, string) (bool, error) { return false, nil }
func (databases) Paths(context.Context, string, int) ([]string, error) {
	return nil, nil
}

// opensDatabases is what a test's database double does.
type opensDatabases interface {
	New(logger log.StandardLogger, path string, rebroadcastIntervalSec int) (kvdb.Instance, error)
}

// memFactory is a kvdb.Factory over maps: what matters here is that one is asked for
// and used.
type memFactory struct {
	mu     sync.Mutex
	opened []string
	closed int
	err    error

	// byPath is one store per NAME, which is what a real factory gives: a database is
	// named, and opening it twice is opening the same rows.
	byPath map[string]*memKV
}

func (f *memFactory) New(_ log.StandardLogger, path string, _ int) (kvdb.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.opened = append(f.opened, path)
	if f.byPath == nil {
		f.byPath = map[string]*memKV{}
	}
	if held, ok := f.byPath[path]; ok {
		return held, nil
	}
	db := &memKV{rows: map[string][]byte{}, factory: f}
	f.byPath[path] = db
	return db, nil
}

func (f *memFactory) counts() (opened []string, closed int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.opened...), f.closed
}

type memKV struct {
	kvdb.Instance
	factory *memFactory

	mu   sync.Mutex
	rows map[string][]byte

	// listErr is a store that answers reads but cannot scan.
	listErr error
}

func (k *memKV) Get(_ context.Context, key string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.rows[datastoreKey(key)]
	if !ok {
		return nil, ds.ErrNotFound
	}
	return v, nil
}

// List is a prefix scan answering whole keys, in the shape a real kvdb answers with.
func (k *memKV) List(_ context.Context, prefix string) ([]string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.listErr != nil {
		return nil, k.listErr
	}
	at := datastoreKey(prefix)
	var out []string
	for key := range k.rows {
		if strings.HasPrefix(key, at) {
			out = append(out, key)
		}
	}
	return out, nil
}

// datastoreKey does what pkg/kvdb does to every key: make it absolute and path-clean
// it, a prefix keeping its trailing separator.
func datastoreKey(key string) string {
	cleaned := path.Clean("/" + key)
	if cleaned == "/" {
		return "/"
	}
	if strings.HasSuffix(key, "/") {
		return cleaned + "/"
	}
	return cleaned
}

func (k *memKV) Put(_ context.Context, key string, v []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.rows[datastoreKey(key)] = v
	return nil
}

func (k *memKV) Delete(_ context.Context, key string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	at := datastoreKey(key)
	if _, ok := k.rows[at]; !ok {
		return ds.ErrNotFound
	}
	delete(k.rows, at)
	return nil
}

// Batch applies its writes on Commit, all at once.
func (k *memKV) Batch(context.Context) (kvdb.Batch, error) { return &memBatch{kv: k}, nil }

type memBatch struct {
	kv   *memKV
	puts map[string][]byte
	dels []string
}

func (b *memBatch) Put(key string, v []byte) error {
	if b.puts == nil {
		b.puts = map[string][]byte{}
	}
	b.puts[key] = v
	return nil
}

func (b *memBatch) Delete(key string) error {
	b.dels = append(b.dels, key)
	return nil
}

func (b *memBatch) Commit() error {
	b.kv.mu.Lock()
	defer b.kv.mu.Unlock()
	for key, v := range b.puts {
		b.kv.rows[datastoreKey(key)] = v
	}
	for _, key := range b.dels {
		delete(b.kv.rows, datastoreKey(key))
	}
	return nil
}

func (k *memKV) Close() {
	k.factory.mu.Lock()
	k.factory.closed++
	k.factory.mu.Unlock()
}

var errTierStartsNothing = errors.New("tier: nothing is started in this test")

// tier records what it was asked to start: what a worker's composition proves is that
// the pool was built and handed over, not what a tier does with a spec.
type tier struct {
	name string

	mu      sync.Mutex
	started []invoke.Spec
}

func (t *tier) Name() string { return t.name }

func (t *tier) Start(context.Context, invoke.Spec) (invoke.Instance, error) {
	return nil, errTierStartsNothing
}

// everythingBuilt answers that every resource was built, to "bafy" and its id.
type everythingBuilt struct{}

func (everythingBuilt) Artifact(_ context.Context, id registry.Identity) (string, error) {
	return "bafy" + id.Resource, nil
}

// overDouble is a worker built of nothing but databases opened from f.
func overDouble(t *testing.T, f opensDatabases) *node {
	t.Helper()
	return &node{Service: &Service{dbs: databases{f}}}
}

// findsItself has placement, on a node of its own that n finds, place every workload
// on n's own worker, and waits until discovery names that worker.
func findsItself(t *testing.T, n *node) {
	t.Helper()
	in := servicetest.New(t, n.net)
	n.joins(in.ID())
	n.advising = placementtest.Serve(t, in)
	servicetest.Meet(t, n.net, n.host.Node, in.Node, placements.Protocol)
	n.advising.SetEvery(service.Worker, placements.Advice{Candidates: []placements.Candidate{{Peer: n.host.ID(), Holds: true}}})
	require.Eventually(t, func() bool {
		found, err := service.Found(n.host.Node, engine.Protocol)
		return err == nil && slices.Contains(found, n.host.ID())
	}, 30*time.Second, 100*time.Millisecond, "discovery never named the node's own worker")
}

// tierNames is what a worker's pool can run.
func tierNames(n *node) []string {
	var out []string
	for _, rt := range n.Tiers() {
		out = append(out, rt.Name())
	}
	return out
}
