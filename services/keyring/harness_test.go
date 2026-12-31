package keyring

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	raftv1 "github.com/taubyte/tau/pkg/proto/gen/tau/raft/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/raft/v1/raftv1connect"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// quickRaft is raft timed for nodes one process apart.
var quickRaft = raft.Timing{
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

// groupsOn opens real raft groups on a test's node.
type groupsOn struct{ node taupeer.Node }

func (g groupsOn) Group(namespace string, opts ...raft.Option) (raft.Cluster, error) {
	return raft.New(g.node, namespace, append(quickRaft.Options(), opts...)...)
}

// machine is an instance the keyring runs on.
type machine struct {
	taupeer.Node
	*service.Served
	root    string
	config  func(into any) error
	running []service.Running
}

func (m *machine) Peer() taupeer.Node         { return m.Node }
func (m *machine) Running() []service.Running { return m.running }
func (m *machine) Root() string               { return m.root }
func (*machine) Cloud() string                { return "keyring-test" }
func (*machine) Region() string               { return "" }
func (*machine) Now() time.Time               { return time.Now() }
func (m *machine) Config(into any) error {
	if m.config != nil {
		return m.config(into)
	}
	return nil
}

var _ service.Host = (*machine)(nil)

// fakeClock is a clock a test moves by hand.
type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{at: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// cluster is n keyring nodes on one mock network.
type cluster struct {
	t     *testing.T
	mn    *taupeer.Mocknet
	opts  []Option
	nodes []*machine
	srvs  []*server
}

func newCluster(t *testing.T, n int, opts ...Option) *cluster {
	t.Helper()
	c := &cluster{t: t, mn: peertest.Net(t), opts: opts}
	for range n {
		c.grow()
	}
	return c
}

// grow starts the keyring on one more node.
func (c *cluster) grow() *server {
	c.t.Helper()
	p := c.mn.Mock(c.t.Context())
	c.t.Cleanup(p.Close)
	require.NoError(c.t, c.mn.LinkAll())
	for _, other := range c.nodes {
		require.NoError(c.t, p.Host().Connect(c.t.Context(), other.Host().Peerstore().PeerInfo(other.ID())))
	}
	return c.run(p)
}

// apart starts the keyring on one more node, linked to none of the others: it
// forms a group of its own until heal links it.
func (c *cluster) apart() *server {
	c.t.Helper()
	p := c.mn.Mock(c.t.Context())
	c.t.Cleanup(p.Close)
	return c.run(p)
}

// heal links every node to every other and connects them.
func (c *cluster) heal() {
	c.t.Helper()
	require.NoError(c.t, c.mn.LinkAll())
	for i, m := range c.nodes {
		for _, other := range c.nodes[i+1:] {
			require.NoError(c.t, m.Host().Connect(c.t.Context(), other.Host().Peerstore().PeerInfo(other.ID())))
		}
	}
}

// run starts the keyring on p.
func (c *cluster) run(p taupeer.Node) *server {
	c.t.Helper()
	m := &machine{Node: p, root: c.t.TempDir(), Served: &service.Served{}}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	m.running = []service.Running{{Service: groupsOn{p}}}
	opts := append([]Option{WithReconcileEvery(30 * time.Millisecond), withSettle(20 * time.Millisecond)}, c.opts...)
	s, err := New(m, opts...)
	require.NoError(c.t, err)
	require.NoError(c.t, s.Start(c.t.Context()))
	c.t.Cleanup(func() { s.Close() })
	c.nodes = append(c.nodes, m)
	c.srvs = append(c.srvs, s.(*server))
	return s.(*server)
}

// stop takes node i out for good: its keyring stops serving, so the others'
// discovery no longer finds it.
func (c *cluster) stop(i int) {
	c.t.Helper()
	require.NoError(c.t, c.srvs[i].Close())
}

func (c *cluster) live() []*server {
	var out []*server
	for _, s := range c.srvs {
		if s.closing() == nil {
			out = append(out, s)
		}
	}
	return out
}

// leader is the live node leading the keyring's storage.
func (c *cluster) leader() *server {
	c.t.Helper()
	var leader *server
	require.Eventually(c.t, func() bool {
		for _, s := range c.live() {
			if s.storage.Leading() {
				leader = s
				return true
			}
		}
		return false
	}, 30*time.Second, 10*time.Millisecond, "no keyring node leads")
	return leader
}

// follower is a live node that does not lead.
func (c *cluster) follower() *server {
	c.t.Helper()
	leader := c.leader()
	for _, s := range c.live() {
		if s != leader {
			return s
		}
	}
	c.t.Fatal("no follower")
	return nil
}

// awaitRing waits for a ring over every live node that every live node holds a
// share of, kept in one group of them all, and returns it.
func (c *cluster) awaitRing() *keyringv1.StoredRing {
	c.t.Helper()
	var newest *keyringv1.StoredRing
	require.Eventually(c.t, func() bool {
		live := c.live()
		if !oneGroup(live) {
			return false
		}
		for _, s := range live {
			all, err := rings(s.storage)
			if err != nil || len(all) == 0 || len(all[0].GetPeers()) != len(live) {
				return false
			}
			if newest != nil && all[0].GetId() != newest.GetId() {
				newest = nil
				return false
			}
			newest = all[0]
			if _, err := s.local.Get(c.t.Context(), newest.GetId()); err != nil {
				return false
			}
		}
		return newest != nil
	}, 60*time.Second, 20*time.Millisecond, "the keyring never settled on a ring over its nodes")
	return newest
}

// oneGroup is whether the live nodes keep their storage in one raft group, each
// naming the same members and every live node among them. Nodes starting apart can
// each form a group of their own, both holding one ring, until the groups merge;
// until then each takes writes the other never sees.
func oneGroup(live []*server) bool {
	var first []peer.ID
	seen := false
	for _, s := range live {
		r, ok := s.storage.(raftStorage)
		if !ok {
			continue
		}
		held, err := r.cluster.Members()
		if err != nil {
			return false
		}
		ids := make([]peer.ID, 0, len(held))
		for _, m := range held {
			ids = append(ids, m.ID)
		}
		slices.Sort(ids)
		if !seen {
			first, seen = ids, true
		}
		if !slices.Equal(ids, first) {
			return false
		}
	}
	for _, s := range live {
		if _, ok := s.storage.(raftStorage); ok && !slices.Contains(first, s.host.ID()) {
			return false
		}
	}
	return true
}

// idle is a keyring over storage that serves nothing and runs no upkeep: a test
// drives it by hand and may give it storage that fails.
func idle(t *testing.T, storage Storage) *server {
	t.Helper()
	return idleOn(t, peertest.Net(t), storage)
}

// idleOn is idle, on a node of mn.
func idleOn(t *testing.T, mn *taupeer.Mocknet, storage Storage) *server {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	m := &machine{Node: p, root: t.TempDir(), Served: &service.Served{}}
	atRest, err := newAtRest(p.Host(), "")
	require.NoError(t, err)
	local, err := openShares(m.root, atRest, systemClock{})
	require.NoError(t, err)
	o, err := resolve(nil)
	require.NoError(t, err)
	srv := &server{}
	srv.assemble(m, storage, local, o)
	t.Cleanup(func() { srv.Close() })
	return srv
}

func ref(name ...string) *keyringv1.KeyRef {
	return &keyringv1.KeyRef{Owner: "test", Name: name}
}

// aad binds a test's key to where it is stored, as the keyring's client does.
func aad(r *keyringv1.KeyRef, ring string) []byte {
	return []byte(keyDir(r) + ring)
}

// storeKey encrypts key to ring and stores it through s, sent again as the
// keyring's clients send it: while it answers Unavailable, as it does while its
// leadership moves, or was not reached. A send the network faulted may have stored
// it, so the answer to a send after it can be the version that send stored.
func storeKey(t *testing.T, s *server, r *keyringv1.KeyRef, ring *keyringv1.StoredRing, key []byte) *keyringv1.Stored {
	t.Helper()
	stored, err := rpctest.Again(t, func() (*keyringv1.Stored, error) { return storeOnce(t, s, r, ring, key) })
	require.NoError(t, err)
	return stored
}

// storeOnce is one store of key, encrypted to ring, through s.
func storeOnce(t *testing.T, s *server, r *keyringv1.KeyRef, ring *keyringv1.StoredRing, key []byte) (*keyringv1.Stored, error) {
	t.Helper()
	public, err := publicOf(ring)
	require.NoError(t, err)
	w, err := tdh.Wrap(public, key, aad(r, ring.GetId()))
	require.NoError(t, err)
	res, err := (&keyringHandler{s}).Store(t.Context(), connect.NewRequest(&keyringv1.StoreRequest{Ref: r, Ring: ring.GetId(), R: w.R, Encrypted: w.WrappedDEK}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// term is the raft term of the keyring's group on node i, as the group answers on
// raft's own protocol, and whether it answered.
func (c *cluster) term(i int) (uint64, bool) {
	c.t.Helper()
	from := c.nodes[(i+1)%len(c.nodes)]
	conn, err := rpc.NewClient(from.Host(), c.nodes[i].ID(), protocol.ID(raft.Protocol(Namespace)))
	if err != nil {
		return 0, false
	}
	defer conn.Close()
	res, err := raftv1connect.NewRaftServiceClient(conn.HTTP(), conn.URL(), codec.Option()).
		ClusterInfo(c.t.Context(), connect.NewRequest(&raftv1.ClusterInfoRequest{}))
	if err != nil {
		return 0, false
	}
	return res.Msg.GetTerm(), true
}

// throughFollower is what step answered on a live node that did not lead the
// keyring's group while it ran, run again until a run is one and is not
// Unavailable. Another node shown to lead in the term the node was in before the
// run means the node led in none of that term, as a term has at most one leader and
// only grows, so a term the same after the run is a run on a node that never led.
func (c *cluster) throughFollower(step func(s *server) error) error {
	c.t.Helper()
	var err error
	require.Eventually(c.t, func() bool {
		for i, s := range c.srvs {
			if s.closing() != nil {
				continue
			}
			before, ok := c.term(i)
			if !ok || !c.ledByAnother(i, before) {
				continue
			}
			err = step(s)
			if after, ok := c.term(i); !ok || after != before {
				continue
			}
			if connect.CodeOf(err) != connect.CodeUnavailable {
				return true
			}
		}
		return false
	}, 30*time.Second, 20*time.Millisecond, "no step ran on a node that did not lead")
	return err
}

// ledByAnother is whether a live node other than i is shown to lead the keyring's
// group in term: its term is term both before and after it says it leads.
func (c *cluster) ledByAnother(i int, term uint64) bool {
	c.t.Helper()
	for j, s := range c.srvs {
		if j == i || s.closing() != nil {
			continue
		}
		if before, ok := c.term(j); !ok || before != term || !s.storage.Leading() {
			continue
		}
		if after, ok := c.term(j); ok && after == term {
			return true
		}
	}
	return false
}

// faults is how many faults the network has made between the cluster's nodes. A
// step that asserts what one call did needs it unchanged across the step.
func (c *cluster) faults() uint64 {
	var n uint64
	for i, a := range c.nodes {
		for _, b := range c.nodes[i+1:] {
			n += c.mn.Faulted(a.ID(), b.ID())
		}
	}
	return n
}

// leadership is s's member of the keyring's raft group in the term it is in, and
// whether it leads in it.
func leadership(s *server) (raft.Leadership, bool) {
	return s.storage.(raftStorage).cluster.Leadership()
}

// openKey combines a threshold of partials from ring's peers into the key.
func openKey(ctx context.Context, c *cluster, k *keyringv1.StoredKey, ring *keyringv1.StoredRing) ([]byte, error) {
	var partials []*tdh.Partial
	for _, s := range c.live() {
		if uint32(len(partials)) == ring.GetThreshold() {
			break
		}
		p, err := (&keyringHandler{s}).Partial(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: k.GetRef(), Version: k.GetVersion(), Copy: k.GetCopy()}))
		if err != nil {
			continue
		}
		partials = append(partials, &tdh.Partial{ID: p.Msg.GetId(), D: p.Msg.GetD()})
	}
	public, err := publicOf(ring)
	if err != nil {
		return nil, err
	}
	return tdh.Unwrap(&tdh.Wrapping{R: k.GetR(), WrappedDEK: k.GetEncrypted()}, public, partials, uint(ring.GetThreshold()), aad(k.GetRef(), ring.GetId()))
}
