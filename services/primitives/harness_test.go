package primitives

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-log/v2"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/invoke"
	kvdbmock "github.com/taubyte/tau/pkg/kvdb/mock"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
	worker "github.com/taubyte/tau/services/worker/client"
	"github.com/taubyte/tau/services/worker/workertest"
)

// A primitives service over a mock consensus and an in-memory record store: these
// tests are about what the service decides, which needs no real election.

const (
	projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"
	jobsID    = "8746407d-ca47-8679-b1b1-2b8ac435f075"
	auditID   = "60354a1e-0093-8d8d-89af-7fff31ea3a67"
	tracesID  = "50efdf6c-3169-846b-9843-e6baa5206070"
	gossipID  = "b16cf21e-9ede-8f18-83fd-0e7d33b752ce"
	deadID    = "555163e0-8c3a-8e18-a707-a7655de7d8be"
	chatterID = "62871793-c057-8eb4-bfd5-885ee6a302cd"
	boundedID = "c8145734-f32a-84ca-992e-9eab2805b105"
	sessionID = "d4e2740c-a91a-827f-a8f5-0e4e7b22b42b"
	pagesID   = "5025e0de-a5af-4076-be30-e8a4f31c2404"
	hotID     = "9a92a287-94ee-42a9-99e4-7bcccac57bbb"
	mirrorID  = "0d0b3770-820f-4581-83f9-229eedb5b7e7"
	rumorsID  = "3e5db10f-81de-4e57-906b-6cfb1d7a243b"
	roomsID   = "0a2ffe3e-eddd-4cb2-a6cc-2303a108907b"
	mayOpenID = "26f60fae-b3b8-4883-b4f2-3a83d8adac9f"
	admitID   = "2cdab913-7565-49d6-8c2d-bcac0440b312"
)

// compiled is a project with every shape these tests need: two logs that must
// not see each other, a queue, a queue that gives up after one delivery, a log
// under crdt, a database — so a refusal by name can be told from a refusal by
// type — a cache of every consensus, one of many instances, and one asking for a
// consensus nothing keeps.
func compiled(t testing.TB) []byte {
	t.Helper()
	return compiledWith(t, "64B")
}

// compiledWith is the fixture with hot's ceiling at hot.
func compiledWith(t testing.TB, hot string) []byte {
	t.Helper()
	return compiledHot(t, "consensus: raft\nsize: "+hot+"\n")
}

// compiledHot is the fixture with hot declared as hot, below its id.
func compiledHot(t testing.TB, hot string) []byte {
	t.Helper()
	c := mappedFrom(t, map[string]string{
		"/project.yaml":           projectYAML,
		"/sync/audit.yaml":        "id: " + auditID + "\nlog:\n    consensus: raft\n",
		"/sync/traces.yaml":       "id: " + tracesID + "\nlog:\n    consensus: raft\n    retention:\n        age: 1h\n",
		"/sync/gossip.yaml":       "id: " + gossipID + "\nlog:\n    consensus: crdt\n",
		"/sync/jobs.yaml":         "id: " + jobsID + "\nqueue:\n    consensus: raft\n    visibility_timeout: 1m\n",
		"/sync/chatter.yaml":      "id: " + chatterID + "\nqueue:\n    consensus: crdt\n",
		"/sync/bounded.yaml":      "id: " + boundedID + "\nqueue:\n    consensus: raft\n    retention:\n        age: 1h\n        size: 8B\n",
		"/sync/fragile.yaml":      "id: " + deadID + "\nqueue:\n    consensus: raft\n    visibility_timeout: 1s\n    max_attempts: 1\n",
		"/cache/pages.yaml":       "id: " + pagesID + "\nconsensus: crdt\nsize: 1MB\nttl: 1m\n",
		"/cache/rumors.yaml":      "id: " + rumorsID + "\nconsensus: gossip\nsize: 1MB\n",
		"/cache/hot.yaml":         "id: " + hotID + "\n" + hot,
		"/cache/mirror.yaml":      "id: " + mirrorID + "\nconsensus: raft\nsize: 1MB\nreplicated: true\n",
		"/cache/rooms.yaml":       "id: " + roomsID + "\nconsensus: raft\nsize: 1MB\ninstances:\n    limit: 3\n    validator: may-open\n",
		"/function/may-open.yaml": "id: " + mayOpenID + "\npackage: admitter\nimplements: instance-validator\nexecution:\n    call: admit\n    timeout: 15s\n    memory: 8MiB\n",
		"/package/admitter.yaml":  "id: " + admitID + "\nwasm: {}\nsource: admitter\noutput: admitter.wasm\n",
		"/database/sessions.yaml": "id: " + sessionID + "\nkv:\n    distributed:\n        consensus: crdt\n        size: 64MB\n",
	})
	return encoded(t, c)
}

const projectYAML = "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n"

// compiledFrom is a project's yaml, by path, compiled by tcc as a build compiles
// it, as the bytes manifests holds.
func compiledFrom(t testing.TB, docs map[string]string) []byte {
	t.Helper()
	return encoded(t, mappedFrom(t, docs))
}

func mappedFrom(t testing.TB, docs map[string]string) *pb.Compiled {
	t.Helper()
	fs := fsys.NewMem()
	for path, doc := range docs {
		require.NoError(t, fs.WriteFile(path, []byte(doc), 0o644))
	}
	comp, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch("main"), schema.WithProject(projectID))
	require.NoError(t, err)
	obj, _, err := comp.Compile(t.Context())
	require.NoError(t, err)
	c, err := specs.Map(obj)
	require.NoError(t, err)
	return c
}

func encoded(t testing.TB, c *pb.Compiled) []byte {
	t.Helper()
	b, err := specs.Encode(c)
	require.NoError(t, err)
	return b
}

// network is a test's swarm: each instance on it connected to those made before it,
// with manifests holding the fixture, so the service reads real declarations rather
// than being told what they are.
type network struct {
	mn        *taupeer.Mocknet
	nodes     []*servicetest.Instance
	reg       *manifeststest.Register
	manifests *servicetest.Instance
	// placement is where the network's workloads run: every worker on n, in the order
	// they were made.
	placement   *placementtest.Placement
	placementAt *servicetest.Instance
	placed      []placements.Candidate
}

func newNetwork(t *testing.T) *network {
	t.Helper()
	return newNetworkOf(t, compiled(t))
}

// newNetworkOf is a network whose manifests holds object as the fixture's deployment,
// or with no manifests at all for a nil one.
func newNetworkOf(t *testing.T, object []byte) *network {
	t.Helper()
	n := &network{mn: peertest.Net(t)}
	if object != nil {
		n.manifests = n.instance(t)
		n.reg = manifeststest.Serve(t, n.manifests)
		n.reg.Publish(t, manifests.Publication{Project: projectID, Environment: "prod", Revision: 1, Compiled: object})
	}
	n.placementAt = n.instance(t)
	n.placement = placementtest.Serve(t, n.placementAt)
	return n
}

// instance is a new instance on n.
func (n *network) instance(t *testing.T) *servicetest.Instance {
	t.Helper()
	in := servicetest.New(t, n.mn, n.nodes...)
	n.nodes = append(n.nodes, in)
	return in
}

// worker is a node on n whose worker answers a, placed by n's placement for every
// workload after those placed before it.
func (n *network) worker(t *testing.T, a worker.Answers) *servicetest.Instance {
	t.Helper()
	in := n.instance(t)
	workertest.Serve(t, in, a)
	n.placed = append(n.placed, placements.Candidate{Peer: in.ID()})
	n.placement.SetEvery(service.Worker, placements.Advice{Candidates: n.placed})
	return in
}

// working is a worker on n listing held's crons and taking their fires.
func (n *network) working(t *testing.T, held *listing, fired *fires) {
	t.Helper()
	n.worker(t, &firing{held: held, fired: fired})
}

// fakeCluster is raft.MockCluster plus a node that is not the leader; the mock alone
// always leads.
type fakeCluster struct {
	*raft.MockCluster

	mu       sync.Mutex
	follower bool
	// leads is who it says may write; elsewhere when unset.
	leads libp2ppeer.ID
	// waiting is the next Leadership read, held once it has read until the test lets
	// it go.
	waiting *paused
}

// paused is a Leadership read held once it has read: read is closed when it has, and
// it answers once resume is closed.
type paused struct{ read, resume chan struct{} }

// pause holds the next Leadership read, once it has read, until resume is closed.
func (c *fakeCluster) pause() *paused {
	p := &paused{read: make(chan struct{}), resume: make(chan struct{})}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waiting = p
	return p
}

// Leadership is the mock's, led in only while this is not a follower.
func (c *fakeCluster) Leadership() (raft.Leadership, bool) {
	c.mu.Lock()
	lead, _ := c.MockCluster.Leadership()
	leads, p := !c.follower, c.waiting
	c.waiting = nil
	c.mu.Unlock()
	if p != nil {
		close(p.read)
		<-p.resume
	}
	return lead, leads
}

// lead makes this the node that may write, in a term after the one it stopped
// leading in, as raft elects it.
func (c *fakeCluster) lead() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.follower {
		c.MockCluster.NextTerm()
	}
	c.follower, c.leads = false, ""
}

// oneGroup answers every namespace with the same group.
type oneGroup struct{ raft.Cluster }

func (g oneGroup) Group(string, ...raft.Option) (raft.Cluster, error) { return g.Cluster, nil }

// freshGroups opens a new fake group for every namespace.
type freshGroups struct{}

func (freshGroups) Group(string, ...raft.Option) (raft.Cluster, error) { return newCluster(), nil }

func newCluster() *fakeCluster {
	return &fakeCluster{MockCluster: raft.NewMockCluster()}
}

func (c *fakeCluster) stepDown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.follower = true
}

func (c *fakeCluster) IsLeader() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.follower
}

func (c *fakeCluster) refuse() error {
	if c.IsLeader() {
		return nil
	}
	return raft.ErrNotLeader
}

func (c *fakeCluster) Set(key string, value []byte, timeout time.Duration) error {
	if err := c.refuse(); err != nil {
		return err
	}
	return c.MockCluster.Set(key, value, timeout)
}

func (c *fakeCluster) Delete(key string, timeout time.Duration) error {
	if err := c.refuse(); err != nil {
		return err
	}
	return c.MockCluster.Delete(key, timeout)
}

func (c *fakeCluster) Batch(ops []raft.BatchOp, timeout time.Duration) error {
	if err := c.refuse(); err != nil {
		return err
	}
	return c.MockCluster.Batch(ops, timeout)
}

func (c *fakeCluster) State() raft.State {
	if c.IsLeader() {
		return raft.Leader
	}
	return raft.Follower
}

// elsewhere is the node this fixture's group says may write: on no swarm, so a
// refusal naming it proves the destination travels and a tasking sent to it cannot
// arrive.
var elsewhere = libp2ppeer.ID("the-other-node")

// Leader names whoever may write, so a refusal can carry it.
func (c *fakeCluster) Leader() (libp2ppeer.ID, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.leads != "" {
		return c.leads, nil
	}
	return elsewhere, nil
}

// follow makes this a follower naming id as the node that may write.
func (c *fakeCluster) follow(id libp2ppeer.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.follower, c.leads = true, id
}

// brittle is a leader whose replicated write can fail (ErrNotLeader, or a timeout),
// which the mock cannot do.
type brittle struct {
	*fakeCluster

	mu       sync.Mutex
	refusing bool
}

func (b *brittle) refuseWrites(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refusing = on
}

func (b *brittle) Batch(ops []raft.BatchOp, timeout time.Duration) error {
	b.mu.Lock()
	refusing := b.refusing
	b.mu.Unlock()
	if refusing {
		return raft.ErrNotLeader
	}
	return b.fakeCluster.Batch(ops, timeout)
}

// leader is what these tests need of a cluster beyond raft.Cluster: a node that
// stops being the one that may write.
type leader interface {
	raft.Cluster
	stepDown()
}

// stores is pkg/kvdb/mock answering a miss with ds.ErrNotFound, as core/kvdb does,
// and able to fail outright: log.go reads the two differently.
type stores struct {
	*kvdbmock.Factory

	mu   sync.Mutex
	sick bool
}

func newStores() *stores { return &stores{Factory: kvdbmock.New()} }

// sicken is a store that cannot answer — not one with nothing to say.
func (s *stores) sicken(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sick = on
}

func (s *stores) failing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sick
}

func (s *stores) open(path string) (kvdb.Instance, error) {
	db, err := s.Factory.New(log.Logger("primitives"), path, 5)
	if err != nil {
		return nil, err
	}
	return &storeDB{Instance: db, stores: s}, nil
}

type storeDB struct {
	kvdb.Instance

	stores *stores
}

func (d *storeDB) Get(ctx context.Context, key string) ([]byte, error) {
	if d.stores.failing() {
		return nil, errors.New("the record store cannot answer")
	}
	raw, err := d.Instance.Get(ctx, key)
	if errors.Is(err, kvdbmock.ErrNotFound) {
		return nil, ds.ErrNotFound
	}
	return raw, err
}

// clock is a time this test moves by hand, because everything the lifecycle
// pass decides — what retention has outlived, what a claim has outlasted — is
// decided against it.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func newClock() *clock {
	return &clock{at: time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)}
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// set puts the clock at a stated moment, which is what a cron test needs of it:
// a schedule is written in wall-clock terms and the case is "03:00 came round",
// not "half an hour went by".
func (c *clock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = at
}

// harness is one started service and the pieces a test moves underneath it.
type harness struct {
	*server
	cluster leader
	stores  *stores
	clock   *clock
	in      *servicetest.Instance
	net     *network
	t       testing.TB
}

// starting starts a service over a leader that always commits.
func starting(t *testing.T, opts ...option) *harness {
	t.Helper()
	return startingOn(t, newCluster(), opts...)
}

// startingOn starts a service and waits for its consensus to form, since the group
// forms off the request path. The cluster is the test's.
func startingOn(t *testing.T, cluster leader, opts ...option) *harness {
	t.Helper()
	return startingIn(t, newNetwork(t), cluster, opts...)
}

// startingIn is startingOn on a network the test shares between nodes, once the
// service finds what is on it.
func startingIn(t *testing.T, n *network, cluster leader, opts ...option) *harness {
	t.Helper()

	in := n.instance(t)
	records := newStores()
	tick := newClock()

	s, err := build(servicetest.As(in, Descriptor.Name), append([]option{
		withConsensus(oneGroup{cluster}),
		withRecords(records.open),
		withClock(tick.now),

		// A period long enough never to fire; tests drive the pass directly.
		withSweep(time.Hour),
	}, opts...)...)
	require.NoError(t, err)

	require.NoError(t, s.serve(t.Context()))
	t.Cleanup(func() { s.Close() })
	found(t, in, n)

	s.formMu.Lock()
	forming := s.forming
	s.formMu.Unlock()
	<-forming

	return &harness{server: s, cluster: cluster, stores: records, clock: tick, in: in, net: n, t: t}
}

// found waits until in finds what serves on n: manifests, a worker, placement,
// another primitives node.
func found(t *testing.T, in *servicetest.Instance, n *network) {
	t.Helper()
	for _, id := range []protocol.ID{manifests.Protocol, worker.Protocol, placements.Protocol, Protocol} {
		if !slices.ContainsFunc(n.nodes, func(o *servicetest.Instance) bool {
			return o != in && slices.Contains(o.Host().Mux().Protocols(), id)
		}) {
			continue
		}
		require.Eventually(t, func() bool { return len(service.Serving(in, id)) > 0 },
			10*time.Second, 10*time.Millisecond, "discovery never found %s", id)
	}
}

// grantFor is what a compute tier hands a seam: the handle, and nothing else.
func grantFor(id string) invoke.Grant {
	return invoke.Grant{Handle: projectID + "/prod/" + id, Label: id}
}

// stored is every key one log's records sit under. It is how a test sees what
// no reader can: a record whose position was never published is reachable
// through nothing else.
func (h *harness) stored(t *testing.T, id string) []string {
	t.Helper()

	_, db, err := h.records.ready()
	require.NoError(t, err)

	at := Spec{Project: projectID, Environment: "prod", Type: logType, Name: id}
	keys, err := db.List(t.Context(), at.Prefix()+"/records/")
	require.NoError(t, err)
	return keys
}

// mockRecords is pkg/kvdb/mock as the opener the service is given.
func mockRecords() Records {
	f := kvdbmock.New()
	return func(name string) (kvdb.Instance, error) { return f.New(log.Logger("primitives"), name, 5) }
}
