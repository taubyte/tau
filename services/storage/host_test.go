package storage

import (
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/storage/client"
)

// storageNode is the instance a storage node would run on: its peer, its databases, and
// the handles of the services it runs beside this one.
type storageNode struct {
	peer.Node
	*service.Served
	t *testing.T

	mu      sync.Mutex
	running []service.Running
	started *server
	config  func(into any) error
	cm      *cmmock.Node
}

// newStorageNode is a node running cm's mocked version: THE REGION'S SETTINGS ARE
// CM'S, which a storage node hears before it serves.
func newStorageNode(t *testing.T, mn *peer.Mocknet) *storageNode {
	t.Helper()
	i := bareNode(t, mn)
	i.cm = cmmock.New(cm.Defaults()).On(i)
	require.NoError(t, i.cm.Start(t.Context()))
	t.Cleanup(func() { i.cm.Close() })
	return i
}

func bytesFor(t *testing.T, n peer.Node) peerBytes {
	t.Helper()
	b, err := bytesOf(n)
	require.NoError(t, err)
	return b
}

// lastLeaf is the last block root links to, read where it is.
func lastLeaf(t *testing.T, b peerBytes, root cid.Cid) cid.Cid {
	t.Helper()
	links, err := b.Links(t.Context(), root)
	require.NoError(t, err)
	require.NotEmpty(t, links, "a file larger than a chunk is a tree")
	return links[len(links)-1]
}

// bareNode is a node running nothing yet.
func bareNode(t *testing.T, mn *peer.Mocknet) *storageNode {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	i := &storageNode{Node: p, Served: &service.Served{}, t: t}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	return i
}

func (i *storageNode) Peer() peer.Node { return i.Node }

func (i *storageNode) Running() []service.Running {
	i.mu.Lock()
	defer i.mu.Unlock()
	return slices.Clone(i.running)
}

func (i *storageNode) Config(into any) error {
	if i.config != nil {
		return i.config(into)
	}
	return nil
}

func (i *storageNode) Cloud() string { return "storage-test" }
func (*storageNode) Region() string  { return "" }
func (*storageNode) Now() time.Time  { return time.Now() }
func (i *storageNode) Root() string  { return i.t.TempDir() }

var _ service.Host = (*storageNode)(nil)

// start runs storage on this instance, as the instance would, and waits until it
// serves.
func (i *storageNode) start(t *testing.T) *server {
	t.Helper()
	made, err := New(i)
	require.NoError(t, err)
	s := made.(*server)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	require.Eventually(t, func() bool { return rpc.Serves(i.Host(), Protocol) }, 10*time.Second, 10*time.Millisecond,
		"storage never served")
	i.started = s
	return s
}

func (i *storageNode) service() *server { return i.started }

func TestStorageRunsFromWhatItsInstanceGivesIt(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	i := newStorageNode(t, mn)

	s := i.start(t)

	at := assetsOf(t, "logs")
	v, err := s.Put(ctx, at, "job-1", Object{ContentType: "text/plain", Metadata: map[string]string{"encoding": "lzw"}}, strings.NewReader("a log"))
	require.NoError(t, err)

	got, err := s.Current(ctx, at, "job-1")
	require.NoError(t, err)
	require.Equal(t, v.Record.RootCID, got.Record.RootCID)
	require.Equal(t, map[string]string{"encoding": "lzw"}, got.Record.Metadata)

	r, err := s.Read(ctx, v.Record.RootCID)
	require.NoError(t, err)
	body, err := io.ReadAll(r)
	require.NoError(t, r.Close())
	require.NoError(t, err)
	require.Equal(t, "a log", string(body))

	buckets, err := s.catalog.Buckets(ctx)
	require.NoError(t, err)
	require.Equal(t, []Address{at}, buckets, "the storageNode it wrote is catalogued")
}

func TestStorageRefusesWhatItCannotStartWith(t *testing.T) {
	mn := peertest.Net(t)
	i := newStorageNode(t, mn)
	i.config = func(any) error { return errors.New("no such key") }
	err := refusal(t, i)
	require.ErrorContains(t, err, "no such key")

	i = newStorageNode(t, mn)
	i.config = func(into any) error {
		into.(*Config).GraceGC = -time.Hour
		return nil
	}
	err = refusal(t, i)
	require.ErrorContains(t, err, "must be positive")
}

func TestTwoStorageNodesHoldOneWrite(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	a, b := newStorageNode(t, mn), newStorageNode(t, mn)
	for _, i := range []*storageNode{a, b} {
		rpc.SetRetry(i.Node, rpc.Retry{For: cutWait})
		i.start(t)
	}
	servicetest.Meet(t, mn, a, b, Protocol)
	servicetest.Finds(t, b, Protocol, a.ID())

	// TWO NODES ARE BOTH THE HOLDERS AND THE BARRIER: the write returns only once
	// b fetched the blocks from a over bitswap and appended the row.
	at := assetsOf(t, "QmPackage")
	content := strings.Repeat("an artifact larger than one block ", 20000)
	v, err := a.service().Put(ctx, at, "job-1", Object{}, strings.NewReader(content))
	require.NoError(t, err)

	root, err := cid.Decode(v.Record.RootCID)
	require.NoError(t, err)
	held, err := b.service().bytes.Has(ctx, root)
	require.NoError(t, err)
	require.True(t, held, "b holds the bytes it was asked to")

	r, err := b.service().Read(ctx, v.Record.RootCID)
	require.NoError(t, err)
	body, err := io.ReadAll(r)
	require.NoError(t, r.Close())
	require.NoError(t, err)
	require.Equal(t, content, string(body))

	got, err := b.service().Current(ctx, at, "job-1")
	require.NoError(t, err)
	require.Equal(t, v.Stamp, got.Stamp)
}

func TestAPeersBlocksAreReadOnlyWhereTheyAre(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	i := newStorageNode(t, mn)
	bytes, err := bytesOf(i.Node)
	require.NoError(t, err)

	content := strings.Repeat("x", 600<<10)
	added, err := bytes.Add(ctx, strings.NewReader(content))
	require.NoError(t, err)
	root := added.root
	require.Equal(t, uint64(len(content)), added.size)

	links, err := bytes.Links(ctx, root)
	require.NoError(t, err)
	require.NotEmpty(t, links, "a file larger than a chunk is a tree")
	leaf, err := bytes.Links(ctx, links[0])
	require.NoError(t, err)
	require.Empty(t, leaf, "a raw leaf links nothing")

	_, err = i.Collect(ctx)
	require.NoError(t, err)
	held, err := bytes.Has(ctx, links[0])
	require.NoError(t, err)
	require.True(t, held, "what an Add stored went before it was released")

	added.release()
	_, err = i.Collect(ctx)
	require.NoError(t, err)
	held, err = bytes.Has(ctx, links[0])
	require.NoError(t, err)
	require.False(t, held, "what no pin keeps stayed")
	_, err = bytes.Links(ctx, links[0])
	require.Error(t, err, "a block not here is an error, never a fetch")

	_, err = bytes.Fetch(ctx, root, "not-a-peer")
	require.Error(t, err)
}

// A FETCH REPLACES A BLOCK THAT ROTTED: the blockstore hands back what it holds
// unchecked, and a holder given a root again after a probe found its copy wrong would
// otherwise keep the rot.
func TestAFetchReplacesABlockThatRotted(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	a, b := newStorageNode(t, mn), newStorageNode(t, mn)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, a.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: b.ID(), Addrs: b.Host().Addrs()}))
	from, to := bytesFor(t, a.Node), bytesFor(t, b.Node)

	added, err := from.Add(ctx, strings.NewReader(strings.Repeat("a block that will rot ", 40000)))
	require.NoError(t, err)
	defer added.release()
	root := added.root
	fetched, err := to.Fetch(ctx, root, a.ID())
	require.NoError(t, err)
	defer fetched.release()
	leaf := lastLeaf(t, to, root)

	require.NoError(t, to.dag.BlockStore().DeleteBlock(ctx, leaf))
	rotten, err := blocks.NewBlockWithCid([]byte("rot"), leaf)
	require.NoError(t, err)
	require.NoError(t, to.dag.BlockStore().Put(ctx, rotten))

	again, err := to.Fetch(ctx, root, a.ID())
	require.NoError(t, err)
	again.release()
	raw, err := to.Block(ctx, leaf)
	require.NoError(t, err)
	sum, err := leaf.Prefix().Sum(raw)
	require.NoError(t, err)
	require.True(t, sum.Equals(leaf), "the fetch kept a block that rotted")
}

// A READ REPLACES A BLOCK THAT ROTTED: the bytes it returns hash to the root, the
// rotted block fetched again from a node that has it.
func TestAReadReplacesABlockThatRotted(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	a, b := newStorageNode(t, mn), newStorageNode(t, mn)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, a.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: b.ID(), Addrs: b.Host().Addrs()}))
	from, to := bytesFor(t, a.Node), bytesFor(t, b.Node)

	content := strings.Repeat("a block that will rot ", 40000)
	added, err := from.Add(ctx, strings.NewReader(content))
	require.NoError(t, err)
	defer added.release()
	root := added.root
	fetched, err := to.Fetch(ctx, root, a.ID())
	require.NoError(t, err)
	defer fetched.release()
	leaf := lastLeaf(t, to, root)
	require.NoError(t, to.dag.BlockStore().DeleteBlock(ctx, leaf))
	rotten, err := blocks.NewBlockWithCid([]byte("rot"), leaf)
	require.NoError(t, err)
	require.NoError(t, to.dag.BlockStore().Put(ctx, rotten))

	r, err := to.Read(ctx, root)
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, r.Close())
	require.NoError(t, err)
	require.Equal(t, content, string(got), "a read returned a block that rotted")
}

// The storage on a client's own node is reached over the route the node keeps to
// itself.
func TestTheStoreOnTheSameNodeIsReached(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	i := newStorageNode(t, mn)
	i.start(t)

	r := client.New(i)
	t.Cleanup(func() { r.Close() })
	defer func() {
		at, held := r.Held()
		require.True(t, held)
		require.Equal(t, i.ID(), at, "the storage on this node was not the one reached")
	}()
	at := assetsOf(t, "objects")
	v, err := r.Put(ctx, at, "o", Object{}, strings.NewReader("reached"))
	require.NoError(t, err)
	current, err := r.Current(ctx, at, "o")
	require.NoError(t, err)
	require.Equal(t, v.Stamp, current.Stamp)
	versions, err := r.Versions(ctx, at, "o", 0)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	listed, err := r.List(ctx, at, "", "", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"o"}, names(listed))
	body, err := r.Read(ctx, v.Record.RootCID)
	require.NoError(t, err)
	got, err := io.ReadAll(body)
	require.NoError(t, body.Close())
	require.NoError(t, err)
	require.Equal(t, "reached", string(got))
	_, err = r.Delete(ctx, at, "o")
	require.NoError(t, err)

	// NOWHERE TO REACH, and every call says so.
	none := client.New(newStorageNode(t, mn))
	_, err = none.Put(ctx, at, "o", Object{}, strings.NewReader("x"))
	require.ErrorIs(t, err, service.ErrNoneRuns)
	_, err = none.Current(ctx, at, "o")
	require.ErrorIs(t, err, service.ErrNoneRuns)
	_, err = none.Versions(ctx, at, "o", 0)
	require.ErrorIs(t, err, service.ErrNoneRuns)
	_, err = none.List(ctx, at, "", "", 0)
	require.ErrorIs(t, err, service.ErrNoneRuns)
	_, err = none.Delete(ctx, at, "o")
	require.ErrorIs(t, err, service.ErrNoneRuns)
	_, err = none.Read(ctx, v.Record.RootCID)
	require.ErrorIs(t, err, service.ErrNoneRuns)
}

// Storage starts with no cm to ask, and serves once one answers, wherever and whenever
// it starts.
func TestStorageServesOnceTheRegionsSettingsAreHeard(t *testing.T) {
	mn := peertest.Net(t)
	i := bareNode(t, mn)
	s, err := New(i)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	require.Never(t, func() bool { return rpc.Serves(i.Host(), Protocol) }, 500*time.Millisecond, 20*time.Millisecond,
		"storage served before it heard the region's settings")

	i.cm = cmmock.New(cm.Defaults()).On(i)
	require.NoError(t, i.cm.Start(t.Context()))
	t.Cleanup(func() { i.cm.Close() })
	require.Eventually(t, func() bool { return rpc.Serves(i.Host(), Protocol) }, 10*time.Second, 20*time.Millisecond,
		"storage never served once cm answered")
}

func TestTheStoreElsewhereIsReachedOverItsProtocol(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	at, from := newStorageNode(t, mn), newStorageNode(t, mn)
	at.start(t)
	servicetest.Meet(t, mn, from, at, Protocol)

	r := client.New(from)
	t.Cleanup(func() { r.Close() })
	where := assetsOf(t, "objects")
	v, err := answered(t, func() (Version, error) { return r.Put(ctx, where, "o", Object{}, strings.NewReader("far")) })
	require.NoError(t, err)
	got, err := at.service().Current(ctx, where, "o")
	require.NoError(t, err)
	require.Equal(t, v.Stamp, got.Stamp, "the write landed on the node discovery named")
	dialled, held := r.Held()
	require.True(t, held)
	require.Equal(t, at.ID(), dialled)
}

// refusal is why storage does not run on h: what New or Start refuses, or nil.
func refusal(t *testing.T, h service.Host) error {
	t.Helper()
	s, err := New(h)
	if err != nil {
		return err
	}
	t.Cleanup(func() { s.Close() })
	return s.Start(t.Context())
}
