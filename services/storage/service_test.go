package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	ds "github.com/ipfs/go-datastore"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	mh "github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/storage/client"
)

// swarm is every node's blockstore, so a fetch takes from the peer it names, and a
// node marked down answers nobody. A block is durable once its node synced since
// storing it; a node marked failing cannot sync.
type swarm struct {
	mu      sync.Mutex
	stores  map[libp2ppeer.ID]map[string][]byte
	durable map[libp2ppeer.ID]map[string]bool
	down    map[libp2ppeer.ID]bool
	failing map[libp2ppeer.ID]bool
	// unreadable is a node whose own copies cannot be read.
	unreadable map[libp2ppeer.ID]bool
	// stalls holds a node's fetches until its channel closes.
	stalls map[libp2ppeer.ID]chan struct{}
	// pins is what storage pinned on each node, by ref; held is what an Add or a
	// Fetch keeps there until it is released. A node's collect deletes what
	// neither keeps, as the node's collector does.
	pins map[libp2ppeer.ID]map[string]cid.Cid
	held map[libp2ppeer.ID]map[string]int
}

func newSwarm() *swarm {
	return &swarm{
		stores:     map[libp2ppeer.ID]map[string][]byte{},
		durable:    map[libp2ppeer.ID]map[string]bool{},
		down:       map[libp2ppeer.ID]bool{},
		failing:    map[libp2ppeer.ID]bool{},
		unreadable: map[libp2ppeer.ID]bool{},
		stalls:     map[libp2ppeer.ID]chan struct{}{},
		pins:       map[libp2ppeer.ID]map[string]cid.Cid{},
		held:       map[libp2ppeer.ID]map[string]int{},
	}
}

// pinned reports whether storage at at pins c for any reference.
func (s *swarm) pinned(at libp2ppeer.ID, c cid.Cid) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.pins[at] {
		if p.Equals(c) {
			return true
		}
	}
	return false
}

func (s *swarm) holdsDurably(at libp2ppeer.ID, c cid.Cid) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.durable[at][c.KeyString()]
}

func (s *swarm) holds(at libp2ppeer.ID, c cid.Cid) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.stores[at][c.KeyString()]
	return ok
}

// nodeBytes is one node's blockstore in the swarm. An object is one raw block.
type nodeBytes struct {
	*memBlocks
	swarm *swarm
	self  libp2ppeer.ID
}

func (b *nodeBytes) Add(_ context.Context, content io.Reader) (stored, error) {
	data, err := io.ReadAll(content)
	if err != nil {
		return stored{}, err
	}
	sum, err := mh.Sum(data, mh.SHA2_256, -1)
	if err != nil {
		return stored{}, err
	}
	c := cid.NewCidV1(cid.Raw, sum)
	h := b.hold(c)
	b.put(c, data)
	return stored{root: c, size: uint64(len(data)), held: h}, nil
}

// swarmHold is c kept on a node until Release.
type swarmHold struct {
	b    *nodeBytes
	c    cid.Cid
	once sync.Once
}

func (h *swarmHold) Release() {
	h.once.Do(func() {
		h.b.swarm.mu.Lock()
		defer h.b.swarm.mu.Unlock()
		if h.b.swarm.held[h.b.self][h.c.KeyString()]--; h.b.swarm.held[h.b.self][h.c.KeyString()] <= 0 {
			delete(h.b.swarm.held[h.b.self], h.c.KeyString())
		}
	})
}

func (b *nodeBytes) hold(c cid.Cid) *swarmHold {
	b.swarm.mu.Lock()
	defer b.swarm.mu.Unlock()
	if b.swarm.held[b.self] == nil {
		b.swarm.held[b.self] = map[string]int{}
	}
	b.swarm.held[b.self][c.KeyString()]++
	return &swarmHold{b: b, c: c}
}

func (b *nodeBytes) Pin(_ context.Context, ref string, root cid.Cid) error {
	b.swarm.mu.Lock()
	defer b.swarm.mu.Unlock()
	if b.swarm.pins[b.self] == nil {
		b.swarm.pins[b.self] = map[string]cid.Cid{}
	}
	b.swarm.pins[b.self][ref] = root
	return nil
}

func (b *nodeBytes) Unpin(_ context.Context, ref string, _ cid.Cid) error {
	b.swarm.mu.Lock()
	defer b.swarm.mu.Unlock()
	delete(b.swarm.pins[b.self], ref)
	return nil
}

func (b *nodeBytes) Pinned(context.Context) (map[string]cid.Cid, error) {
	b.swarm.mu.Lock()
	defer b.swarm.mu.Unlock()
	out := make(map[string]cid.Cid, len(b.swarm.pins[b.self]))
	for ref, c := range b.swarm.pins[b.self] {
		out[ref] = c
	}
	return out, nil
}

// collect deletes every block of this node no pin or hold keeps, as the node's
// collector does, and says how many.
func (b *nodeBytes) collect() int {
	b.swarm.mu.Lock()
	kept := map[string]bool{}
	for _, c := range b.swarm.pins[b.self] {
		kept[c.KeyString()] = true
	}
	for k := range b.swarm.held[b.self] {
		kept[k] = true
	}
	var gone []string
	for k := range b.swarm.stores[b.self] {
		if !kept[k] {
			gone = append(gone, k)
			delete(b.swarm.stores[b.self], k)
			delete(b.swarm.durable[b.self], k)
		}
	}
	b.swarm.mu.Unlock()
	b.mu.Lock()
	for _, k := range gone {
		delete(b.present, k)
	}
	b.mu.Unlock()
	return len(gone)
}

// hashesTo is data hashing to c.
func hashesTo(c cid.Cid, data []byte) bool {
	sum, err := c.Prefix().Sum(data)
	return err == nil && sum.Equals(c)
}

func (b *nodeBytes) put(c cid.Cid, data []byte) {
	b.swarm.mu.Lock()
	if b.swarm.stores[b.self] == nil {
		b.swarm.stores[b.self] = map[string][]byte{}
	}
	b.swarm.stores[b.self][c.KeyString()] = data
	b.swarm.mu.Unlock()
	b.add(c)
}

func (b *nodeBytes) Fetch(ctx context.Context, root cid.Cid, from libp2ppeer.ID) (stored, error) {
	b.swarm.mu.Lock()
	stall := b.swarm.stalls[b.self]
	b.swarm.mu.Unlock()
	if stall != nil {
		select {
		case <-stall:
		case <-ctx.Done():
			return stored{}, ctx.Err()
		}
	}
	h := b.hold(root)
	b.swarm.mu.Lock()
	down := b.swarm.down[b.self] || b.swarm.down[from]
	data, ok := b.swarm.stores[from][root.KeyString()]
	// What a node has already is read where it is, as a blockstore reads before
	// it asks, unless it rotted: a fetch replaces a block that does not hash to its
	// cid (bytes.go).
	if here, have := b.swarm.stores[b.self][root.KeyString()]; have && hashesTo(root, here) {
		data, ok = here, true
	}
	b.swarm.mu.Unlock()
	if down {
		h.Release()
		return stored{}, errors.New("unreachable")
	}
	if !ok {
		h.Release()
		return stored{}, fmt.Errorf("%s does not have %s", from, root)
	}
	b.put(root, data)
	return stored{root: root, held: h}, nil
}

func (b *nodeBytes) Block(_ context.Context, c cid.Cid) ([]byte, error) {
	b.swarm.mu.Lock()
	defer b.swarm.mu.Unlock()
	data, ok := b.swarm.stores[b.self][c.KeyString()]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotHeld, c)
	}
	return data, nil
}

// lose drops c from this node, as a disk that failed does.
func (b *nodeBytes) lose(c cid.Cid) {
	b.swarm.mu.Lock()
	delete(b.swarm.stores[b.self], c.KeyString())
	delete(b.swarm.durable[b.self], c.KeyString())
	b.swarm.mu.Unlock()
	b.mu.Lock()
	delete(b.present, c.KeyString())
	b.mu.Unlock()
}

func (b *nodeBytes) Sync(context.Context) error {
	b.swarm.mu.Lock()
	defer b.swarm.mu.Unlock()
	if b.swarm.failing[b.self] {
		return errors.New("the disk refused the sync")
	}
	if b.swarm.durable[b.self] == nil {
		b.swarm.durable[b.self] = map[string]bool{}
	}
	for k := range b.swarm.stores[b.self] {
		b.swarm.durable[b.self][k] = true
	}
	return nil
}

func (b *nodeBytes) Read(_ context.Context, root cid.Cid) (io.ReadSeekCloser, error) {
	b.swarm.mu.Lock()
	defer b.swarm.mu.Unlock()
	if b.swarm.unreadable[b.self] {
		return nil, errors.New("the disk refused the read")
	}
	for _, store := range b.swarm.stores {
		if data, ok := store[root.KeyString()]; ok {
			return nopSeekCloser{bytes.NewReader(data)}, nil
		}
	}
	return nil, fmt.Errorf("nobody has %s", root)
}

type nopSeekCloser struct{ *bytes.Reader }

func (nopSeekCloser) Close() error { return nil }

// memShards opens a shard as an ordered map; a down node's shards refuse writes.
type memShards struct {
	mu   sync.Mutex
	open map[uint16]*orderedMem
}

func (m *memShards) Open(_ context.Context, shard uint16) (Datastore, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.open == nil {
		m.open = map[uint16]*orderedMem{}
	}
	store := newOrderedMem()
	m.open[shard] = store
	return store, nil
}

func (m *memShards) Close(_ context.Context, shard uint16, _ Datastore) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.open, shard)
	return nil
}

func (m *memShards) held() []uint16 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []uint16
	for s := range m.open {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

type fixedCatalog []Address

func (c fixedCatalog) Buckets(context.Context) ([]Address, error) { return c, nil }

// withheld is a catalog that lists nothing until it is opened, so a node opens no
// shard before it knows the region it is in.
type withheld struct {
	of     Catalog
	opened atomic.Bool
}

func (w *withheld) Buckets(ctx context.Context) ([]Address, error) {
	if !w.opened.Load() {
		return nil, nil
	}
	return w.of.Buckets(ctx)
}

// cluster is n storage nodes on one mocknet. They find each other by discovery once
// they are connected: a node joins the region when it does.
type cluster struct {
	mn    *taupeer.Mocknet
	nodes []*server
	// peers are the nodes the servers run on, in their order.
	peers  []taupeer.Node
	shards []*memShards
	swarm  *swarm
	ids    []libp2ppeer.ID
	// caller runs no storage: a build backend asking.
	caller taupeer.Node
	// cm is the region's settings every node reads.
	cm *cmmock.CM
	// clocks are the nodes' own, each the wall clock until a test moves it.
	clocks []*movable
}

// movable is a node's clock: the wall clock until a test sets it, read as safely
// by the node's own goroutines as by the test.
type movable struct{ at atomic.Pointer[time.Time] }

func (m *movable) now() time.Time {
	if at := m.at.Load(); at != nil {
		return *at
	}
	return time.Now()
}

func (m *movable) set(at time.Time) { m.at.Store(&at) }

// clockOf is the clock of the cluster's peer with this id.
func (c *cluster) clockOf(id string) *movable {
	for i, n := range c.nodes {
		if n.self == id {
			return c.clocks[i]
		}
	}
	return nil
}

// newCluster is n storage nodes that have found each other, each holding the shards
// placement among them all gives it.
func newCluster(t *testing.T, n int, catalog Catalog, opts ...option) *cluster {
	t.Helper()
	c := apart(t, n, catalog, opts...)
	c.join(t, c.every()...)
	for _, s := range c.nodes {
		require.NoError(t, s.reconcile(t.Context()))
	}
	return c
}

// apart is n storage nodes that have found nobody: each is a region of one until it
// joins others. Their first passes are done, the catalog withheld from them.
func apart(t *testing.T, n int, catalog Catalog, opts ...option) *cluster {
	t.Helper()
	mn := peertest.Net(t)
	c := &cluster{mn: mn, swarm: newSwarm(), cm: cmmock.New(cm.Defaults())}
	nodes := make([]taupeer.Node, n)
	for i := range nodes {
		nodes[i] = mn.Mock(t.Context())
		t.Cleanup(nodes[i].Close)
		rpc.SetRetry(nodes[i], rpc.Retry{For: cutWait})
		c.ids = append(c.ids, nodes[i].ID())
	}
	c.peers = nodes
	c.caller = mn.Mock(t.Context())
	t.Cleanup(c.caller.Close)
	require.NoError(t, mn.LinkAll())

	listed := &withheld{of: catalog}
	for _, p := range nodes {
		shards := &memShards{}
		clock := &movable{}
		s, err := build(p, Config{}, append([]option{
			withClock(clock.now),
			withBytes(&nodeBytes{memBlocks: newMemBlocks(), swarm: c.swarm, self: p.ID()}),
			withLocal(newOrderedMem()),
			withShards(shards),
			withCatalog(listed),
			withSweep(time.Hour),
		}, opts...)...)
		require.NoError(t, err)
		s.region = c.cm
		require.NoError(t, s.serve(t.Context()))
		t.Cleanup(func() { s.Close() })
		c.nodes = append(c.nodes, s)
		c.shards = append(c.shards, shards)
		c.clocks = append(c.clocks, clock)
	}
	// Every node's first maintenance pass is done before a test drives the cluster:
	// the next is an hour away, so the passes a test runs are the only ones. Settling
	// pins is the pass's last step but pruning, and it holds collectMu while it runs.
	for _, s := range c.nodes {
		require.Eventually(t, func() bool {
			s.collectMu.Lock()
			defer s.collectMu.Unlock()
			return !s.settled.IsZero()
		}, 10*time.Second, 5*time.Millisecond, "a first pass never finished")
	}
	listed.opened.Store(true)
	return c
}

// every is the index of each of the cluster's nodes.
func (c *cluster) every() []int {
	out := make([]int, len(c.nodes))
	for i := range out {
		out[i] = i
	}
	return out
}

// join connects the nodes at idx to each other, and waits until each finds the rest.
func (c *cluster) join(t *testing.T, idx ...int) {
	t.Helper()
	for _, i := range idx {
		for _, j := range idx {
			if i < j {
				from, at := c.peers[i], c.peers[j]
				servicetest.Meet(t, c.mn, from, at, Protocol)
				servicetest.Finds(t, at, Protocol, from.ID())
			}
		}
	}
}

// down is node i gone while node by still names it, as a node that died is named until
// its addresses age out: its peer closes before its server, so nobody hears it stop
// serving.
func (c *cluster) down(t *testing.T, i, by int) {
	t.Helper()
	c.peers[i].Close()
	// Its host is gone, and what closing the server says about that does not matter.
	c.nodes[i].Close()
	servicetest.Finds(t, c.peers[by], Protocol, c.ids[i])
}

// forget is from's discovery no longer naming id: its addresses aged out, as a node's
// do once it has been gone long enough.
func forget(t *testing.T, from taupeer.Node, id libp2ppeer.ID) {
	t.Helper()
	from.Host().Peerstore().ClearAddrs(id)
	from.Host().Peerstore().RemovePeer(id)
	require.Eventually(t, func() bool { return !slices.Contains(discovery.Find(from, Protocol).Known(), id) },
		10*time.Second, 10*time.Millisecond, "%s was never forgotten", id)
}

// node is the cluster's peer with this id.
func (c *cluster) node(id string) *server {
	for _, n := range c.nodes {
		if n.self == id {
			return n
		}
	}
	return nil
}

// cutWait is how long a storage node in these tests sends an ask of another again:
// past the longest a test network cuts a pair apart.
const cutWait = 2 * time.Second

// client is node from asking node to as a caller does, sending again what the
// contract says to send again.
func (c *cluster) client(t *testing.T, from, to int) caller {
	t.Helper()
	return caller{t: t, remote: c.remote(t, from, to)}
}

// remote is node from asking node to, each call sent once; a node never dials itself,
// so asking itself is the caller asking it.
func (c *cluster) remote(t *testing.T, from, to int) *client.Remote {
	t.Helper()
	at := c.caller
	if from != to {
		at = c.peers[from]
	}
	cl, err := client.New(at).At(c.ids[to])
	require.NoError(t, err)
	t.Cleanup(func() { cl.Close() })
	return cl
}

// answered is call's first answer the service gave: it is sent again while the
// contract says to, Unavailable or never reached, but for ErrUnderHeld, the one
// Unavailable the service answers itself, which is a test's to assert.
func answered[T any](t testing.TB, call func() (T, error)) (T, error) {
	var (
		v   T
		err error
	)
	rpc.Retry{}.Do(t.Context(), func() error {
		if v, err = call(); rpctest.SendAgain(err) && !errors.Is(err, ErrUnderHeld) {
			return err
		}
		return nil
	})
	return v, err
}

// caller is one storage node as a caller reaches it over the wire, every call
// answered.
type caller struct {
	t      testing.TB
	remote *client.Remote
}

var _ Store = caller{}

func (c caller) Put(ctx context.Context, at Address, name string, o Object, content io.Reader) (Version, error) {
	body, err := io.ReadAll(content)
	if err != nil {
		return Version{}, err
	}
	return answered(c.t, func() (Version, error) { return c.remote.Put(ctx, at, name, o, bytes.NewReader(body)) })
}

func (c caller) Current(ctx context.Context, at Address, name string) (Version, error) {
	return answered(c.t, func() (Version, error) { return c.remote.Current(ctx, at, name) })
}

func (c caller) Versions(ctx context.Context, at Address, name string, limit int) ([]Version, error) {
	return answered(c.t, func() ([]Version, error) { return c.remote.Versions(ctx, at, name, limit) })
}

func (c caller) List(ctx context.Context, at Address, prefix, after string, limit int) ([]Version, error) {
	return answered(c.t, func() ([]Version, error) { return c.remote.List(ctx, at, prefix, after, limit) })
}

func (c caller) Delete(ctx context.Context, at Address, name string) (Version, error) {
	return answered(c.t, func() (Version, error) { return c.remote.Delete(ctx, at, name) })
}

func (c caller) Size(ctx context.Context, at Address) (uint64, error) {
	return answered(c.t, func() (uint64, error) { return c.remote.Size(ctx, at) })
}

// Read is every byte under root, read again from the start while the stream carrying
// them failed as the contract says to send again.
func (c caller) Read(ctx context.Context, root string) (io.ReadCloser, error) {
	body, err := answered(c.t, func() ([]byte, error) {
		r, err := c.remote.Read(ctx, root)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return io.ReadAll(r)
	})
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(body)), nil
}

// put writes content as the next version of name through node from, and waits until
// every holder has it.
func (c *cluster) put(t *testing.T, from int, at Address, name, content string, o Object) Version {
	t.Helper()
	v, err := c.client(t, from, from).Put(t.Context(), at, name, o, strings.NewReader(content))
	require.NoError(t, err)
	c.settled(t, at, v)
	return v
}

// deleted deletes name through node from, and waits until every holder of its index
// has the tombstone.
func (c *cluster) deleted(t *testing.T, from int, at Address, name string) Version {
	t.Helper()
	v, err := c.client(t, from, from).Delete(t.Context(), at, name)
	require.NoError(t, err)
	c.settled(t, at, v)
	return v
}

// settled waits until every holder placement names has v: its row in each copy of
// the index, and its bytes, kept durably with a record of what for. A write returns
// once as many as the cloud promises have it, and the rest take it as their asks land.
func (c *cluster) settled(t *testing.T, at Address, v Version) {
	t.Helper()
	replicas := cm.Defaults().StorageReplicas
	shard, err := shardOf(at.Bucket())
	require.NoError(t, err)
	key, err := versionKey(at, v.Name, v.Stamp, v.Writer)
	require.NoError(t, err)
	for _, h := range indexHolders(shard, c.nodes[0].placement(), replicas) {
		copyOf := shardOn(t, c, slices.Index(c.ids, peerOf(t, h)), at)
		require.Eventually(t, func() bool {
			has, err := copyOf.Has(t.Context(), ds.RawKey(key))
			return err == nil && has
		}, 10*time.Second, 10*time.Millisecond, "%s holds %s's index and never had the row", h, at)
	}
	if v.Record.Tombstone {
		return
	}
	root, err := cid.Decode(v.Record.RootCID)
	require.NoError(t, err)
	holders, err := blockHolders(root.String(), c.nodes[0].placement(), replicas)
	require.NoError(t, err)
	for _, h := range holders {
		require.Eventually(t, func() bool {
			refs, err := c.node(h).local.ReferencesTo(t.Context(), root)
			return err == nil && len(refs) > 0 && c.swarm.holdsDurably(peerOf(t, h), root)
		}, 10*time.Second, 10*time.Millisecond, "%s is a holder of %s and never kept it", h, root)
	}
}

// lone is a node on a network of its own.
func lone(t *testing.T) taupeer.Node {
	t.Helper()
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	return p
}

func assetsOf(t *testing.T, instance string) Address {
	t.Helper()
	a, err := client.NewAddress("shop", "prod", client.AssetsBucket, instance)
	require.NoError(t, err)
	return a
}

func TestAPutIsHeldByItsHoldersAndReadFromAnyNode(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 4, fixedCatalog{at})

	v, err := c.client(t, 0, 0).Put(t.Context(), at, "build-1", Object{ContentType: "application/gzip"}, strings.NewReader("the artifact"))
	require.NoError(t, err)
	require.Equal(t, uint64(len("the artifact")), v.Record.Size)
	require.Equal(t, "application/gzip", v.Record.ContentType)

	root, err := cid.Decode(v.Record.RootCID)
	require.NoError(t, err)
	holders, err := blockHolders(root.String(), c.nodes[0].placement(), cm.Defaults().StorageReplicas)
	require.NoError(t, err)
	require.Len(t, holders, cm.Defaults().StorageReplicas)

	// AS MANY AS THE CLOUD PROMISES HOLD IT DURABLY WHEN THE PUT RETURNS, and the
	// rest once their asks land.
	durable := 0
	for _, h := range holders {
		if c.swarm.holdsDurably(peerOf(t, h), root) {
			durable++
		}
	}
	require.GreaterOrEqual(t, durable, cm.Defaults().StorageBarrier, "the put returned before the cloud's promise was kept")
	for _, h := range holders {
		require.Eventually(t, func() bool {
			refs, err := c.node(h).local.ReferencesTo(t.Context(), root)
			return err == nil && len(refs) == 1 && c.swarm.holdsDurably(peerOf(t, h), root)
		}, 10*time.Second, 10*time.Millisecond, "%s is a holder and has no durable copy, or no record of what for", h)
		require.NotEmpty(t, c.node(h).local.store.(*orderedMem).synced, "%s acknowledged rows a crash can take", h)
	}

	for i := range c.nodes {
		require.Eventually(t, func() bool {
			got, err := c.client(t, i, i).Current(t.Context(), at, "build-1")
			return err == nil && got.Record.RootCID == v.Record.RootCID && got.Stamp == v.Stamp
		}, 10*time.Second, 10*time.Millisecond, "node %d never read the version written", i)
	}
}

func TestAPutTooFewNodesTookIsNoVersion(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 3, fixedCatalog{at})

	// Two of three cannot fetch from anyone: the writer alone holds it, under K.
	for _, id := range c.ids[1:] {
		c.swarm.down[id] = true
	}
	_, err := c.client(t, 0, 0).Put(t.Context(), at, "build-1", Object{}, strings.NewReader("lost"))
	require.ErrorIs(t, err, ErrUnderHeld)

	for _, id := range c.ids[1:] {
		c.swarm.down[id] = false
	}
	_, err = c.client(t, 1, 1).Current(t.Context(), at, "build-1")
	require.ErrorIs(t, err, ErrNotFound, "an unacknowledged write left a version")
}

// A HOLDER THAT STALLS HOLDS UP NO WRITE: a put returns once as many holders as the
// cloud promises have it, and the holder still fetching goes on and takes it.
func TestAHolderThatStallsHoldsUpNoWrite(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 4, fixedCatalog{at})
	stall := make(chan struct{})
	c.swarm.mu.Lock()
	c.swarm.stalls[c.ids[1]] = stall
	c.swarm.mu.Unlock()
	released := false
	release := func() {
		if !released {
			released = true
			close(stall)
		}
	}
	t.Cleanup(release)

	done := make(chan error, 1)
	var v Version
	go func() {
		var err error
		v, err = c.client(t, 0, 0).Put(t.Context(), at, "build-1", Object{}, strings.NewReader("one holder stalls"))
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("a put waited on a holder that stalled")
	}

	root, err := cid.Decode(v.Record.RootCID)
	require.NoError(t, err)
	holders, err := blockHolders(root.String(), c.nodes[0].placement(), cm.Defaults().StorageReplicas)
	require.NoError(t, err)
	release()
	if slices.Contains(holders, c.ids[1].String()) {
		require.Eventually(t, func() bool { return c.swarm.holds(c.ids[1], root) }, 10*time.Second, 20*time.Millisecond,
			"the holder that stalled never took the write once it could")
	}
}

// A NODE THAT CANNOT MAKE ITS COPY DURABLE DOES NOT COUNT IT: the writer promises
// copies, and nothing brings back one a crash takes.
func TestACopyThatCannotBeMadeDurableIsNotHeld(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 3, fixedCatalog{at})
	for _, id := range c.ids[1:] {
		c.swarm.failing[id] = true
	}
	_, err := c.client(t, 0, 0).Put(t.Context(), at, "build-1", Object{}, strings.NewReader("volatile"))
	require.ErrorIs(t, err, ErrUnderHeld)
}

func TestADeleteIsATombstoneAcknowledgedLikeAPut(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 3, fixedCatalog{at})
	cl := c.client(t, 0, 1)

	put, err := cl.Put(t.Context(), at, "build-1", Object{}, strings.NewReader("one"))
	require.NoError(t, err)
	del, err := cl.Delete(t.Context(), at, "build-1")
	require.NoError(t, err)
	require.True(t, del.Record.Tombstone)
	require.Greater(t, del.Stamp, put.Stamp)

	_, err = c.client(t, 2, 2).Current(t.Context(), at, "build-1")
	require.ErrorIs(t, err, ErrNotFound)

	vs, err := c.client(t, 2, 0).Versions(t.Context(), at, "build-1", 0)
	require.NoError(t, err)
	require.Len(t, vs, 2)
	require.True(t, vs[0].Record.Tombstone, "newest first")
	require.Equal(t, put.Record.RootCID, vs[1].Record.RootCID)

	vs, err = c.client(t, 2, 0).Versions(t.Context(), at, "build-1", 1)
	require.NoError(t, err)
	require.Len(t, vs, 1)
}

func TestANodeThatHoldsNoIndexAsksOneThatDoes(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 5, fixedCatalog{at})
	shard, err := shardOf(at.Bucket())
	require.NoError(t, err)
	holders := indexHolders(shard, c.nodes[0].placement(), cm.Defaults().StorageReplicas)

	outside := -1
	for i, n := range c.nodes {
		if !slices.Contains(holders, n.self) {
			outside = i
		}
	}
	require.GreaterOrEqual(t, outside, 0, "five nodes and three holders leave someone out")

	_, err = c.client(t, outside, outside).Put(t.Context(), at, "build-1", Object{}, strings.NewReader("one"))
	require.NoError(t, err)
	got, err := c.client(t, outside, outside).Current(t.Context(), at, "build-1")
	require.NoError(t, err)
	require.EqualValues(t, 3, got.Record.Size)
	require.Empty(t, c.shards[outside].held(), "a node placement does not name opened the index")
}

func TestAShardIsOpenedWhereThePlacementAndTheCatalogPutIt(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 4, fixedCatalog{at})
	shard, err := shardOf(at.Bucket())
	require.NoError(t, err)
	holders := indexHolders(shard, c.nodes[0].placement(), cm.Defaults().StorageReplicas)

	for i, n := range c.nodes {
		require.NoError(t, n.reconcile(t.Context()))
		if slices.Contains(holders, n.self) {
			require.Equal(t, []uint16{shard}, c.shards[i].held(), "node %d is a holder", i)
		} else {
			require.Empty(t, c.shards[i].held(), "node %d is not", i)
		}
	}
}

func TestABucketTheCatalogHasNotHeardOfStaysOpenOnceWritten(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 3, fixedCatalog{})

	_, err := c.client(t, 0, 0).Put(t.Context(), at, "build-1", Object{}, strings.NewReader("one"))
	require.NoError(t, err)
	shard, err := shardOf(at.Bucket())
	require.NoError(t, err)
	for i, n := range c.nodes {
		require.Eventually(t, func() bool {
			seen, err := n.local.Seen(t.Context())
			return err == nil && slices.Contains(seen, at)
		}, 10*time.Second, 10*time.Millisecond, "node %d was never written its row", i)
		require.NoError(t, n.reconcile(t.Context()))
		require.Equal(t, []uint16{shard}, c.shards[i].held(), "node %d closed a shard it was written", i)
	}
}

func TestWhatNewRefuses(t *testing.T) {
	p := lone(t)

	full := []option{
		withBytes(&nodeBytes{memBlocks: newMemBlocks(), swarm: newSwarm(), self: p.ID()}),
		withLocal(newOrderedMem()), withShards(&memShards{}), withCatalog(fixedCatalog{}),
	}
	type testCase struct {
		drop int
		want error
	}
	for _, tc := range []testCase{{0, ErrNoBytes}, {2, ErrNoShards}, {3, ErrNoCatalog}} {
		opts := slices.Delete(slices.Clone(full), tc.drop, tc.drop+1)
		_, err := build(p, Config{}, opts...)
		require.ErrorIs(t, err, tc.want)
	}
	_, err := build(p, Config{}, slices.Delete(slices.Clone(full), 1, 2)...)
	require.ErrorContains(t, err, "no local store")
	_, err = build(nil, Config{}, full...)
	require.ErrorContains(t, err, "no node")
	_, err = build(p, Config{}, append(full, withSweep(0))...)
	require.Error(t, err)

	s, err := build(p, Config{}, full...)
	require.NoError(t, err)
	require.NoError(t, s.serve(t.Context()))
	require.Error(t, s.serve(t.Context()), "started twice")
	require.NoError(t, s.Close())
	require.Error(t, s.serve(t.Context()), "started after close")
}

func TestAOneNodeStoreIsItsOwnBar(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 1, fixedCatalog{at})

	w, err := c.client(t, 0, 0).Put(t.Context(), at, "build-1", Object{}, strings.NewReader("alone"))
	require.NoError(t, err)
	got, err := c.client(t, 0, 0).Current(t.Context(), at, "build-1")
	require.NoError(t, err)
	require.Equal(t, w.Record.RootCID, got.Record.RootCID)
}

func TestASettingChangedInCmIsReadWithNoRestart(t *testing.T) {
	ctx := t.Context()
	c := newCluster(t, 1, fixedCatalog{})

	replicas, barrier, err := c.nodes[0].promise(ctx)
	require.NoError(t, err)
	require.Equal(t, cm.Defaults().StorageReplicas, replicas)
	require.Equal(t, cm.Defaults().StorageBarrier, barrier)

	// The client a node reads cm through keeps an answer for cm.Recheck (its
	// own tests); storage keeps none, so what cm says is what the next write uses.
	changed := cm.Defaults()
	changed.StorageReplicas, changed.StorageBarrier = 5, 3
	c.cm.Set(changed)
	replicas, barrier, err = c.nodes[0].promise(ctx)
	require.NoError(t, err)
	require.Equal(t, 5, replicas)
	require.Equal(t, 3, barrier)
}

func TestANodeThatHasNotHeardTheRegionsSettingsWritesNothing(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 1, fixedCatalog{at})
	c.cm.Fail(errors.New("no cm in reach"))

	_, err := c.client(t, 0, 0).Put(t.Context(), at, "build-1", Object{}, strings.NewReader("x"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "settings have not been heard")
}

// A HOLDER DISCOVERY NAMES AND NOBODY REACHES takes nothing, so a write it was to
// hold with this node is not acknowledged as held twice.
func TestAHolderDiscoveryNamesButNobodyReachesHoldsNothing(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 1, fixedCatalog{at})
	servicetest.Gone(t, c.mn, c.peers[0], c.mn.Mock(t.Context()), Protocol)

	_, err := c.client(t, 0, 0).Put(t.Context(), at, "build-1", Object{}, strings.NewReader("x"))
	require.ErrorIs(t, err, ErrUnderHeld, "a write one of two holders took was acknowledged")
}
