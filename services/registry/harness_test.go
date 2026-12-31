package registry

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/ipfs/go-cid"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/filetree"
	"github.com/taubyte/tau/pkg/proto/codec"
	raftv1 "github.com/taubyte/tau/pkg/proto/gen/tau/raft/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/raft/v1/raftv1connect"
	registryv1 "github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1/registryv1connect"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/rendezvous"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	"github.com/taubyte/tau/services/registry/client"
)

// quick is the registry's timing in a test: a repair every 50ms, and a node checks
// what it holds only when a test asks. A keep waits as long as it does in a cloud:
// a holder's want lost to a reset stream is sent again only on bitswap's 30s
// rebroadcast, and a keep giving up then would fail on what the repair heals.
var quick = Timing{Repair: 50 * time.Millisecond, Keep: DefaultTiming.Keep, Fetch: 30 * time.Second, Verify: time.Hour}

// holding is a region whose artifacts are on replicas nodes, a keep waiting for
// barrier of them.
func holding(replicas, barrier int) cm.Region {
	r := cm.Defaults()
	r.RegistryReplicas, r.RegistryBarrier = replicas, barrier
	return r
}

// cloud is registry nodes, each beside a cm answering the region's settings, a node
// of its own running manifests, which they read what each deployment runs from, and
// a node running nothing that the test calls them from.
type cloud struct {
	t     *testing.T
	mn    *taupeer.Mocknet
	nodes []*servicetest.Instance
	regs  []*server

	deploys   *servicetest.Instance
	published *manifeststest.Register

	caller  *servicetest.Instance
	reach   *client.Client
	remotes map[int]*client.Remote
}

func newCloud(t *testing.T, n int, region cm.Region, timing Timing) *cloud {
	t.Helper()
	c := &cloud{t: t, mn: peertest.Net(t)}
	c.deploys = servicetest.New(t, c.mn)
	c.published = manifeststest.Serve(t, c.deploys)
	for range n {
		c.add(region, timing)
	}
	c.settle()
	return c
}

// add is one more registry node, beside the cm it reads the region's settings from.
func (c *cloud) add(region cm.Region, timing Timing) (*server, *cmmock.CM) {
	c.t.Helper()
	others := c.nodes
	if c.deploys != nil {
		others = append([]*servicetest.Instance{c.deploys}, others...)
	}
	in := servicetest.New(c.t, c.mn, others...)
	m := cmmock.New(region)
	in.Start(c.t, service.CM, m.On(in.For(c.t, service.CM)))
	s, err := New(in.For(c.t, service.Registry), withTiming(timing))
	require.NoError(c.t, err)
	in.Start(c.t, service.Registry, s)
	c.nodes, c.regs = append(c.nodes, in), append(c.regs, s.(*server))
	return s.(*server), m
}

// settle waits until each node finds every other and the index has a leader.
func (c *cloud) settle() {
	c.t.Helper()
	nodes := make([]taupeer.Node, len(c.nodes))
	for i, in := range c.nodes {
		nodes[i] = in
	}
	if c.deploys != nil {
		nodes = append(nodes, c.deploys)
	}
	servicetest.Told(c.t, nodes...)
	for _, in := range c.nodes {
		var others []libp2ppeer.ID
		for _, o := range c.nodes {
			if o != in {
				others = append(others, o.ID())
			}
		}
		servicetest.Finds(c.t, in, client.Protocol, others...)
		if c.deploys != nil {
			servicetest.Finds(c.t, in, manifests.Protocol, c.deploys.ID())
		}
	}
	require.Eventually(c.t, func() bool {
		l := c.leader()
		return l != nil && l.db.Group().Settled()
	}, 60*time.Second, 20*time.Millisecond, "the index never elected a leader that applied what came before it")
}

func (c *cloud) leader() *server {
	for _, s := range c.regs {
		if s.db.Group().IsLeader() {
			return s
		}
	}
	return nil
}

// closeLeader closes the node leading the index, shown to lead by its term the same
// before and after it said it leads, and answers which node that was and the term it
// led in.
func (c *cloud) closeLeader() (int, uint64) {
	c.t.Helper()
	closed, term := -1, uint64(0)
	waitFor(c.t, func() bool {
		for i, s := range c.regs {
			before, ok := c.term(i)
			if !ok || !s.db.Group().IsLeader() {
				continue
			}
			if after, ok := c.term(i); !ok || after != before {
				continue
			}
			c.nodes[i].Close()
			closed, term = i, before
			return true
		}
		return false
	}, "no node was shown to lead the index")
	return closed, term
}

// indexedEverywhere is whether every node's index says exactly want hold root.
func (c *cloud) indexedEverywhere(root string, want []string) bool {
	c.t.Helper()
	for _, s := range c.regs {
		if !slices.Equal(indexed(c.t, s, root), want) {
			return false
		}
	}
	return true
}

// held marks a holder on the index through the node at i, sent again while it is
// Unavailable, as it is while the index's leadership moves.
func (c *cloud) held(i int, req *registryv1.HeldRequest) {
	c.t.Helper()
	wire := c.wire(i)
	var err error
	waitFor(c.t, func() bool {
		_, err = wire.Held(c.t.Context(), connect.NewRequest(req))
		return !rpctest.SendAgain(err)
	}, "every Held was Unavailable or never reached")
	require.NoError(c.t, err)
}

// term is the raft term of the index's group on the node at i, as the group answers
// on raft's own protocol, and whether it answered.
func (c *cloud) term(i int) (uint64, bool) {
	c.t.Helper()
	conn, err := rpc.NewClient(c.calling().Host(), c.nodes[i].ID(), protocol.ID(raft.Protocol(client.Descriptor.Name)))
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

// onFollower is what step answered on a node that did not lead the index while it
// ran, run again until a run is one. Another node shown to lead in the term the node
// was in before the run means the node led in none of that term, as a term has at
// most one leader, and a term only grows. So a term the same after the run as before
// it is a run on a node that never led. The node not leading proves nothing alone: a
// candidate does not lead yet, and can win the term it began while the step runs.
func (c *cloud) onFollower(step func(i int) error) error {
	c.t.Helper()
	return c.followed(step, false)
}

// throughFollower is onFollower, run again too while the step is Unavailable, which
// the index answers while its leadership moves.
func (c *cloud) throughFollower(step func(i int) error) error {
	c.t.Helper()
	return c.followed(step, true)
}

func (c *cloud) followed(step func(i int) error, retried bool) error {
	c.t.Helper()
	var err error
	waitFor(c.t, func() bool {
		for i := range c.regs {
			before, ok := c.term(i)
			if !ok || !c.ledByAnother(i, before) {
				continue
			}
			err = step(i)
			if after, ok := c.term(i); !ok || after != before {
				continue
			}
			if !retried || connect.CodeOf(err) != connect.CodeUnavailable {
				return true
			}
		}
		return false
	}, "no step ran on a node that did not lead")
	return err
}

// ledByAnother is whether a node other than the one at i is shown to lead the index
// in term: its term is term both before and after it says it leads.
func (c *cloud) ledByAnother(i int, term uint64) bool {
	c.t.Helper()
	for j, s := range c.regs {
		if j == i {
			continue
		}
		if before, ok := c.term(j); !ok || before != term || !s.db.Group().IsLeader() {
			continue
		}
		if after, ok := c.term(j); ok && after == term {
			return true
		}
	}
	return false
}

// calling is the node the test calls from, made once, beside every registry node
// there is by then.
func (c *cloud) calling() *servicetest.Instance {
	c.t.Helper()
	if c.caller == nil {
		c.caller = servicetest.New(c.t, c.mn, c.nodes...)
		c.reach = client.New(c.caller.Node)
		c.t.Cleanup(func() { c.reach.Close() })
		c.remotes = map[int]*client.Remote{}
	}
	return c.caller
}

// discovered is the registry as the caller reaches it, through discovery.
func (c *cloud) discovered() *client.Client {
	c.t.Helper()
	in := c.calling()
	for _, n := range c.nodes {
		servicetest.Finds(c.t, in, client.Protocol, n.ID())
	}
	return c.reach
}

// at is the registry node at i, as the caller reaches it.
func (c *cloud) at(i int) *client.Remote {
	c.t.Helper()
	c.calling()
	if r, ok := c.remotes[i]; ok {
		return r
	}
	r, err := c.reach.At(c.nodes[i].ID())
	require.NoError(c.t, err)
	c.t.Cleanup(func() { r.Close() })
	c.remotes[i] = r
	return r
}

// wire is the registry's protocol on the node at i, spoken as it is sent.
func (c *cloud) wire(i int) registryv1connect.RegistryServiceClient {
	c.t.Helper()
	conn, err := rpc.NewClient(c.calling().Host(), c.nodes[i].ID(), client.Protocol)
	require.NoError(c.t, err)
	c.t.Cleanup(conn.Close)
	return registryv1connect.NewRegistryServiceClient(conn.HTTP(), conn.URL(), codec.Option())
}

// read is every byte a read answers.
func (c *cloud) read(r io.ReadCloser, err error) []byte {
	c.t.Helper()
	require.NoError(c.t, err)
	defer r.Close()
	b, err := io.ReadAll(r)
	require.NoError(c.t, err)
	return b
}

// reads is what reads an artifact's bytes: a registry node, or the registry as
// discovery reaches it.
type reads interface {
	Read(ctx context.Context, cid string) (io.ReadCloser, error)
}

// heldBy reads only what its node holds itself.
type heldBy struct{ r *client.Remote }

func (h heldBy) Read(ctx context.Context, root string) (io.ReadCloser, error) {
	return h.r.Here(ctx, root)
}

// opened is what r answers of a read of root, read whole: a read is sent again, from
// its start, as the client sends one again.
func (c *cloud) opened(r reads, root string) ([]byte, error) {
	c.t.Helper()
	var b []byte
	err := rpc.Retry{}.Repeat(c.t.Context(), rpc.Reads{}, func(ctx context.Context) error {
		rc, err := r.Read(ctx, root)
		if err != nil {
			return err
		}
		defer rc.Close()
		b, err = io.ReadAll(rc)
		return err
	})
	return b, err
}

// bytesOf is every byte r reads under root, failing the test when it cannot.
func (c *cloud) bytesOf(r reads, root string) []byte {
	c.t.Helper()
	b, err := c.opened(r, root)
	require.NoError(c.t, err)
	return b
}

// here is every byte the node at i holds itself under root.
func (c *cloud) here(i int, root string) []byte {
	c.t.Helper()
	return c.bytesOf(heldBy{c.at(i)}, root)
}

// keepOn keeps b as id on the node at i, built for a revision declaring nothing,
// failing the test when it cannot.
func (c *cloud) keepOn(i int, id client.Identity, b []byte) client.Kept {
	c.t.Helper()
	return c.keepAs(i, id, client.Limits{}, b)
}

// resolved is what the node at i answers of id, asked again as a read is: while it is
// Unavailable, as it is while the index has no leader to ask of an artifact it has not
// heard of, or its answer was lost.
func (c *cloud) resolved(i int, id client.Identity) (client.Artifact, error) {
	c.t.Helper()
	var a client.Artifact
	var err error
	waitFor(c.t, func() bool {
		a, err = c.at(i).Resolve(c.t.Context(), id)
		return !rpc.Reads{}.Again(err)
	}, "every resolve was Unavailable")
	return a, err
}

// keepAt is what the node at i answers of a keep of b as id, built for a revision
// declaring said. A keep answered Unavailable, as one is while the index's leadership
// moves, is sent again, as a caller is told to.
// keepAt is what the node at i answers of a keep of b as id, built for a revision
// declaring said.
func (c *cloud) keepAt(i int, id client.Identity, said client.Limits, b []byte) (client.Kept, error) {
	c.t.Helper()
	s, err := c.stored(b, false)
	require.NoError(c.t, err)
	return c.keepStored(i, id, said, s)
}

// treeAt is keepAt for a tar kept as its tree.
func (c *cloud) treeAt(i int, id client.Identity, said client.Limits, archive []byte) (client.Kept, error) {
	c.t.Helper()
	s, err := c.stored(archive, true)
	if err != nil {
		return client.Kept{}, err
	}
	return c.keepStored(i, id, said, s)
}

// keepStored is what the node at i answers of a keep of s as id, sent again as the
// client sends a read: while it is Unavailable, as it is while the index's leadership
// moves or the fetch has not finished, or its answer was lost.
func (c *cloud) keepStored(i int, id client.Identity, said client.Limits, s client.Stored) (client.Kept, error) {
	c.t.Helper()
	var k client.Kept
	err := rpc.Retry{}.Repeat(c.t.Context(), rpc.Reads{}, func(ctx context.Context) error {
		var err error
		k, err = c.at(i).Keep(ctx, id, said, s)
		return err
	})
	return k, err
}

// writing is a write to the DAG of s's node, holding what it adds until it ends.
func writing(s *server) *taupeer.Writing { return s.blocks.pins.Writing(s.blocks.dag) }

// addedBy is the root of b, added through w.
func addedBy(t *testing.T, w *taupeer.Writing, b []byte) cid.Cid {
	t.Helper()
	nd, err := w.AddFile(t.Context(), bytes.NewReader(b))
	require.NoError(t, err)
	return nd.Cid()
}

// built is b as the calling node holds it, for a keep to name.
func (c *cloud) built(b []byte) client.Stored {
	c.t.Helper()
	s, err := c.stored(b, false)
	require.NoError(c.t, err)
	return s
}

// stored is b on the calling node's DAG, as a builder holds what it built until the
// registry holds it: pinned, as the tree of its files when tree says b is a tar.
func (c *cloud) stored(b []byte, tree bool) (client.Stored, error) {
	c.t.Helper()
	ctx := c.t.Context()
	n := c.calling().Node
	dag, err := n.DAG()
	require.NoError(c.t, err)
	w := n.Pins().Writing(dag)
	defer w.Release()
	var root cid.Cid
	if tree {
		if root, err = filetree.Add(ctx, w, bytes.NewReader(b)); err != nil {
			return client.Stored{}, err
		}
	} else {
		nd, err := w.AddFile(ctx, bytes.NewReader(b))
		require.NoError(c.t, err)
		root = nd.Cid()
	}
	require.NoError(c.t, w.Pin(ctx, "built", root, taupeer.Tree))
	size, err := filetree.Size(ctx, dag, root)
	require.NoError(c.t, err)
	return client.Stored{CID: root, Size: size, From: n.ID()}, nil
}

// keepAs keeps b as id on the node at i, built for a revision declaring said,
// failing the test when it cannot.
func (c *cloud) keepAs(i int, id client.Identity, said client.Limits, b []byte) client.Kept {
	c.t.Helper()
	k, err := c.keepAt(i, id, said, b)
	require.NoError(c.t, err)
	return k
}

// desired is the ids of the nodes that should hold root, as every node computes it.
func (c *cloud) desired(root string, replicas int) []string {
	var peers []rendezvous.Peer
	for _, s := range c.regs {
		peers = append(peers, rendezvous.Peer{ID: s.self.String(), Accepts: true})
	}
	out := rendezvous.Desired(root, peers, replicas)
	slices.Sort(out)
	return out
}

// holders is the ids of the nodes holding root, as each says itself.
func (c *cloud) holders(root string) []string {
	c.t.Helper()
	r, err := cid.Decode(root)
	require.NoError(c.t, err)
	var out []string
	for _, s := range c.regs {
		if ok, err := s.local.has(c.t.Context(), r); err == nil && ok {
			out = append(out, s.self.String())
		}
	}
	slices.Sort(out)
	return out
}

// indexed is the ids of the nodes the index of s says hold root.
func indexed(t *testing.T, s *server, root string) []string {
	t.Helper()
	h, err := s.index.holders(t.Context(), root)
	require.NoError(t, err)
	return h
}

// content is n bytes no test shares with another.
func content(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// shop is an artifact's identity, as prod built it.
func shop(commit string) client.Identity { return shopIn("prod", commit) }

// shopIn is the artifact environment built of shop's resource at commit.
func shopIn(environment, commit string) client.Identity {
	return client.Identity{Project: "c2a0d8b4-6f1e-4a43-9d22-7a8a5e9f0b11", Environment: environment, Resource: "5f9a7c1e-2b3d-4e8f-a1c4-6d7e8f9a0b12", Commit: commit}
}

// blocksHere is how many blocks s's DAG holds.
func blocksHere(t *testing.T, s *server) int {
	t.Helper()
	all, err := s.blocks.dag.BlockStore().AllKeysChan(t.Context())
	require.NoError(t, err)
	n := 0
	for range all {
		n++
	}
	return n
}

// collected runs the collector of s's node, as the node runs it every so often.
func collected(t *testing.T, s *server) {
	if _, err := s.blocks.node.Collect(t.Context()); err != nil {
		t.Errorf("collecting: %v", err)
	}
}

// blocksLeft is how many blocks s's node holds once its collector ran.
func blocksLeft(t *testing.T, s *server) int {
	collected(t, s)
	return blocksHere(t, s)
}

// collectedAway reports whether c is gone from s's node once its collector ran.
func collectedAway(t *testing.T, s *server, c cid.Cid) bool {
	collected(t, s)
	has, err := s.blocks.dag.BlockStore().Has(t.Context(), c)
	return err == nil && !has
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	require.Eventually(t, cond, 30*time.Second, 20*time.Millisecond, msg)
}
