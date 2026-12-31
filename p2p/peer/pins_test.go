package peer

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/boxo/ipld/merkledag"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/p2p/keypair"
)

// added is a file of three or more blocks added to n's DAG, and every block under it.
func added(t *testing.T, n Node, content string) (cid.Cid, []cid.Cid) {
	t.Helper()
	ctx := t.Context()
	nd, err := dagOf(t, n).AddFile(ctx, strings.NewReader(content), nil)
	require.NoError(t, err)
	var all []cid.Cid
	seen := cid.NewSet()
	require.NoError(t, merkledag.Walk(ctx, merkledag.GetLinksWithDAG(dagOf(t, n)), nd.Cid(), func(c cid.Cid) bool {
		if !seen.Visit(c) {
			return false
		}
		all = append(all, c)
		return true
	}))
	require.Greater(t, len(all), 2)
	return nd.Cid(), all
}

func here(t *testing.T, n Node, c cid.Cid) bool {
	t.Helper()
	has, err := dagOf(t, n).HasBlock(t.Context(), c)
	require.NoError(t, err)
	return has
}

func collect(t *testing.T, n Node) Collected {
	t.Helper()
	out, err := n.Collect(t.Context())
	require.NoError(t, err)
	return out
}

func big(s string) string { return strings.Repeat(s, 100000) }

func TestACollectionDeletesWhatNoPinKeeps(t *testing.T) {
	n := testNet(t).Mock(t.Context())
	defer n.Close()
	registry := scopeOf(t, n, "registry")
	kept, keptAll := added(t, registry, big("kept "))
	gone, goneAll := added(t, registry, big("gone "))
	require.NoError(t, registry.Pins().Pin(t.Context(), "artifact", kept, Tree))

	out := collect(t, n)
	require.Equal(t, len(goneAll), out.Deleted)
	for _, c := range keptAll {
		require.True(t, here(t, n, c), "a block under a pinned tree was deleted")
	}
	for _, c := range goneAll {
		require.False(t, here(t, n, c), "a block nothing keeps was kept")
	}
	require.False(t, here(t, n, gone))
}

func TestABlockStaysWhileAnyOwnerOrReasonKeepsIt(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	registry, storage := scopeOf(t, n, "registry"), scopeOf(t, n, "storage")
	root, _ := added(t, registry, big("shared "))
	require.NoError(t, registry.Pins().Pin(ctx, "a", root, Tree))
	require.NoError(t, registry.Pins().Pin(ctx, "b", root, Tree))
	require.NoError(t, storage.Pins().Pin(ctx, "a", root, Tree))

	for _, step := range []struct {
		owner Node
		ref   string
	}{{registry, "a"}, {storage, "a"}} {
		require.NoError(t, step.owner.Pins().Unpin(ctx, step.ref, root))
		collect(t, n)
		require.True(t, here(t, n, root), "a block still pinned was deleted")
	}
	pinned, err := registry.Pins().Pinned(ctx, "a", root)
	require.NoError(t, err)
	require.False(t, pinned)

	require.NoError(t, registry.Pins().Unpin(ctx, "b", root))
	collect(t, n)
	require.False(t, here(t, n, root))
	require.NoError(t, registry.Pins().Unpin(ctx, "b", root), "unpinning what is not pinned")
}

func TestABlockPinKeepsOnlyItsBlock(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	root, all := added(t, n, big("one block "))
	require.NoError(t, n.Pins().Pin(ctx, "only", root, Block))
	collect(t, n)
	require.True(t, here(t, n, root))
	for _, c := range all[1:] {
		require.False(t, here(t, n, c), "a block pin kept what its block links to")
	}
}

// A block kept for itself is still walked when a tree pin reaches it, in whatever
// order the pins are read.
func TestABlockPinDoesNotStopATreeBelowIt(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	root, all := added(t, n, big("both "))
	require.NoError(t, n.Pins().Pin(ctx, "block", root, Block))
	require.NoError(t, n.Pins().Pin(ctx, "tree", root, Tree))
	collect(t, n)
	for _, c := range all {
		require.True(t, here(t, n, c))
	}
}

// A tree not all here is a fetch under way: what is here of it stays, and a
// collection deletes what nothing keeps all the same.
func TestATreeNotAllHereKeepsWhatIsHereOfIt(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	root, all := added(t, n, big("partial "))
	stray, _ := added(t, n, big("stray "))
	require.NoError(t, n.Pins().Pin(ctx, "partial", root, Tree))
	missing := all[len(all)-1]
	require.NoError(t, dagOf(t, n).BlockStore().DeleteBlock(ctx, missing))

	collect(t, n)
	for _, c := range all {
		require.Equal(t, c != missing, here(t, n, c), "%s", c)
	}
	require.False(t, here(t, n, stray))
}

func TestAHoldKeepsATreeUntilItIsReleased(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	registry := scopeOf(t, n, "registry")
	root, all := added(t, registry, big("read "))
	first, second := registry.Pins().Hold(root, Tree), n.Pins().Hold(root, Tree)
	block := n.Pins().Hold(all[1], Block)

	collect(t, n)
	require.True(t, here(t, n, root))
	first.Release()
	first.Release()
	collect(t, n)
	require.True(t, here(t, n, root), "one hold let go of what another keeps")
	second.Release()
	collect(t, n)
	require.False(t, here(t, n, root))
	require.True(t, here(t, n, all[1]), "a block hold")
	block.Release()
	collect(t, n)
	require.False(t, here(t, n, all[1]))
}

func TestAPinAwaitedBeforeItsBlocksArriveKeepsThemAsTheyDo(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	elsewhere := testNet(t).Mock(ctx)
	defer elsewhere.Close()
	root, all := added(t, elsewhere, big("fetched "))

	require.NoError(t, n.Pins().Pin(ctx, "fetch", root, Tree))
	require.Zero(t, collect(t, n).Kept, "a pin whose root is not here yet")

	for _, c := range all {
		b, err := dagOf(t, elsewhere).BlockStore().Get(ctx, c)
		require.NoError(t, err)
		require.NoError(t, dagOf(t, n).WriteBlock(ctx, b))
	}
	out := collect(t, n)
	require.Zero(t, out.Deleted)
	require.Equal(t, len(all), out.Kept)
}

// A collection waits for every lease: a write and the pin that keeps it are never
// split by one.
// written is every block under root, read from dag.
func written(t *testing.T, dag ipld.DAGService, root cid.Cid) []cid.Cid {
	t.Helper()
	var all []cid.Cid
	seen := cid.NewSet()
	require.NoError(t, merkledag.Walk(t.Context(), merkledag.GetLinksWithDAG(dag), root, func(c cid.Cid) bool {
		if !seen.Visit(c) {
			return false
		}
		all = append(all, c)
		return true
	}))
	return all
}

// A write's blocks are kept by the write until it ends, by a collection that runs
// between any two of them too.
func TestAWritesBlocksAreKeptUntilItEnds(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	registry := scopeOf(t, n, "registry")

	pinned := registry.Pins().Writing(dagOf(t, n))
	root, err := pinned.AddFile(ctx, strings.NewReader(big("pinned ")))
	require.NoError(t, err)
	all := written(t, dagOf(t, n), root.Cid())
	collect(t, n)
	for _, c := range all {
		require.True(t, here(t, n, c), "a block of a write under way was deleted")
	}
	require.NoError(t, pinned.Pin(ctx, "kept", root.Cid(), Tree))
	require.NoError(t, registry.Pins().Sync(ctx))
	collect(t, n)
	for _, c := range all {
		require.True(t, here(t, n, c))
	}

	dropped := registry.Pins().Writing(dagOf(t, n))
	other, err := dropped.AddFile(ctx, strings.NewReader(big("dropped ")))
	require.NoError(t, err)
	b, err := blocks.NewBlockWithCid([]byte("a block"), cid.NewCidV1(cid.Raw, mustSum(t, "a block")))
	require.NoError(t, err)
	require.NoError(t, dropped.WriteBlock(ctx, b))
	collect(t, n)
	require.True(t, here(t, n, other.Cid()))
	require.True(t, here(t, n, b.Cid()))
	dropped.Release()
	dropped.Release()
	collect(t, n)
	require.False(t, here(t, n, other.Cid()), "a write let go kept its blocks")
	require.False(t, here(t, n, b.Cid()))

	held := registry.Pins().Writing(dagOf(t, n))
	nd, err := held.AddFile(ctx, strings.NewReader(big("held ")))
	require.NoError(t, err)
	h := held.Keep(nd.Cid(), Tree)
	collect(t, n)
	require.True(t, here(t, n, nd.Cid()))
	h.Release()
	collect(t, n)
	require.False(t, here(t, n, nd.Cid()))
}

// What a write reads is held from before it asks, as what it adds is: a block here
// that nothing keeps stays once a write has read it, whichever way it was read, until
// the write ends.
func TestAWritesReadsAreKeptUntilItEnds(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	root, all := added(t, n, big("read "))
	byGet, byMany, bySession := all[0], all[1:2], all[2:]

	w := n.Pins().Writing(dagOf(t, n))
	_, err := w.Get(ctx, byGet)
	require.NoError(t, err)
	for o := range w.GetMany(ctx, byMany) {
		require.NoError(t, o.Err)
	}
	for o := range w.Session(ctx).GetMany(ctx, bySession) {
		require.NoError(t, o.Err)
	}
	collect(t, n)
	for _, c := range all {
		require.True(t, here(t, n, c), "a block a write read was deleted")
	}
	w.Release()
	collect(t, n)
	require.False(t, here(t, n, root))
}

func mustSum(t *testing.T, s string) multihash.Multihash {
	t.Helper()
	mh, err := multihash.Sum([]byte(s), multihash.SHA2_256, -1)
	require.NoError(t, err)
	return mh
}

// A collection waits for a pin being written, and a pin for a collection running.
func TestAPinLandsWhollyBeforeOrAfterACollection(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	for i := range 20 {
		w := n.Pins().Writing(dagOf(t, n))
		nd, err := w.AddFile(ctx, strings.NewReader(big(fmt.Sprintf("race %d ", i))))
		require.NoError(t, err)
		var wg sync.WaitGroup
		wg.Go(func() { n.Collect(ctx) })
		require.NoError(t, w.Pin(ctx, "raced", nd.Cid(), Tree))
		wg.Wait()
		collect(t, n)
		for _, c := range written(t, dagOf(t, n), nd.Cid()) {
			require.True(t, here(t, n, c))
		}
	}
}

func TestOnlyARottedBlockIsDeletedAsRotted(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	root, _ := added(t, n, big("sound "))
	rotted, err := n.Rotted(ctx, root)
	require.NoError(t, err)
	require.False(t, rotted)
	require.True(t, here(t, n, root))

	b, err := blocks.NewBlockWithCid([]byte("not what it was"), root)
	require.NoError(t, err)
	require.NoError(t, dagOf(t, n).BlockStore().Put(ctx, b))
	rotted, err = n.Rotted(ctx, root)
	require.NoError(t, err)
	require.True(t, rotted)
	require.False(t, here(t, n, root))

	rotted, err = n.Rotted(ctx, root)
	require.NoError(t, err)
	require.False(t, rotted, "a block not held")
}

func TestAPinIsOfAKind(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	root, _ := added(t, n, big("kind "))
	require.Error(t, n.Pins().Pin(ctx, "x", root, Kind('z')))
}

// A NODE COLLECTS BY ITSELF, every so often, and keeps what a pin keeps; a node that
// closes stops collecting before its DAG closes.
func TestANodeCollectsByItself(t *testing.T) {
	ctx := t.Context()
	m := NewMocknet()
	t.Cleanup(func() { m.Close() })
	n := m.Mock(ctx)
	w := n.Pins().Writing(dagOf(t, n))
	kept, err := w.AddFile(ctx, strings.NewReader(big("kept ")))
	require.NoError(t, err)
	require.NoError(t, w.Pin(ctx, "kept", kept.Cid(), Tree))
	left, _ := added(t, n, big("left "))
	require.Eventually(t, func() bool { return !here(t, n, left) }, 10*time.Second, 20*time.Millisecond,
		"a node never collected a block no pin keeps")
	require.True(t, here(t, n, kept.Cid()))
	n.Close()
}

// An owner lists its own pins, and no other owner's.
func TestAnOwnerListsItsOwnPins(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()
	a, _ := added(t, n, big("listed a "))
	b, _ := added(t, n, big("listed b "))
	storage, registry := scopeOf(t, n, "storage").Pins(), scopeOf(t, n, "registry").Pins()
	require.NoError(t, storage.Pin(ctx, "/refs/one/two", a, Tree))
	require.NoError(t, storage.Pin(ctx, "block", b, Block))
	require.NoError(t, registry.Pin(ctx, "held", a, Tree))

	listed, err := storage.List(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []Pin{{Ref: "/refs/one/two", Cid: a, Kind: Tree}, {Ref: "block", Cid: b, Kind: Block}}, listed)
	listed, err = registry.List(ctx)
	require.NoError(t, err)
	require.Equal(t, []Pin{{Ref: "held", Cid: a, Kind: Tree}}, listed)
	listed, err = n.Pins().List(ctx)
	require.NoError(t, err)
	require.Empty(t, listed)
}

func TestPinsOutliveTheirNode(t *testing.T) {
	root, key := t.TempDir(), keypair.NewRaw()
	open := func() Node {
		n, err := New(context.Background(), root, key, nil, []string{"/ip4/127.0.0.1/tcp/0"}, nil, true, false)
		require.NoError(t, err)
		return n
	}
	n := open()
	c, _ := added(t, scopeOf(t, n, "registry"), big("durable "))
	require.NoError(t, scopeOf(t, n, "registry").Pins().Pin(t.Context(), "kept", c, Tree))
	require.NoError(t, scopeOf(t, n, "registry").Pins().Sync(t.Context()))
	n.Close()

	n = open()
	defer n.Close()
	pinned, err := scopeOf(t, n, "registry").Pins().Pinned(t.Context(), "kept", c)
	require.NoError(t, err)
	require.True(t, pinned)
	collect(t, n)
	require.True(t, here(t, n, c))
}
