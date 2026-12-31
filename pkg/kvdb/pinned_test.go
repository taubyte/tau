package kvdb

import (
	"context"
	"testing"
	"time"

	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-cid"
	ds "github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	ipld "github.com/ipfs/go-ipld-format"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

func rawNode(data string) ipld.Node { return merkledag.NewRawNode([]byte(data)) }

type pinnedView struct {
	t    *testing.T
	node peer.Node
	dag  *peer.DAGService
	view *pinnedDAG
}

func newPinnedView(t *testing.T) pinnedView {
	t.Helper()
	node := mockPeer(t, peertest.Net(t))
	dag, err := node.DAG()
	require.NoError(t, err)
	view, ok := newPinnedDAG(dag, node.Pins(), "db", node.Store()).(*pinnedDAG)
	require.True(t, ok, "a database over the node's own log syncs its blocks with its store")
	return pinnedView{t: t, node: node, dag: dag, view: view}
}

func (v pinnedView) pinned(c cid.Cid) bool {
	v.t.Helper()
	pinned, err := v.node.Pins().Pinned(v.t.Context(), "db", c)
	require.NoError(v.t, err)
	return pinned
}

func (v pinnedView) here(c cid.Cid) bool {
	v.t.Helper()
	has, err := v.dag.HasBlock(v.t.Context(), c)
	require.NoError(v.t, err)
	return has
}

func (v pinnedView) collect() {
	v.t.Helper()
	_, err := v.node.Collect(v.t.Context())
	require.NoError(v.t, err)
}

// stored writes nd to the node's DAG in no database's name, held until the test
// reads it.
func (v pinnedView) stored(nd ipld.Node) *peer.Held {
	v.t.Helper()
	held := v.node.Pins().Hold(nd.Cid(), peer.Block)
	require.NoError(v.t, v.dag.WriteBlock(v.t.Context(), nd))
	return held
}

// EVERY WAY A DATABASE WRITES A BLOCK PINS IT, and every way it removes one unpins
// it: only the node's collector deletes the block.
func TestADatabasePinsWhatItWritesAndUnpinsWhatItRemoves(t *testing.T) {
	v := newPinnedView(t)
	ctx := t.Context()
	one, two, three, four := rawNode("one"), rawNode("two"), rawNode("three"), rawNode("four")

	require.NoError(t, v.view.Add(ctx, one))
	require.NoError(t, v.view.AddMany(ctx, []ipld.Node{two, three}))
	require.NoError(t, v.view.WriteBlock(ctx, four))
	v.collect()
	for _, nd := range []ipld.Node{one, two, three, four} {
		require.True(t, v.pinned(nd.Cid()))
		require.True(t, v.here(nd.Cid()), "a collection took a block a database wrote")
	}

	watched := v.node.Pins().Hold(one.Cid(), peer.Block)
	require.NoError(t, v.view.Remove(ctx, one.Cid()))
	require.NoError(t, v.view.RemoveMany(ctx, []cid.Cid{two.Cid(), three.Cid()}))
	require.True(t, v.here(one.Cid()), "a database deleted a block itself")
	watched.Release()
	v.collect()
	for _, nd := range []ipld.Node{one, two, three} {
		require.False(t, v.pinned(nd.Cid()))
		require.False(t, v.here(nd.Cid()), "a block no database pins outlived the collection")
	}
	require.True(t, v.here(four.Cid()))
}

// EVERY WAY A DATABASE READS A BLOCK PINS IT, so a block it fetched is not
// collected before the database records it.
func TestADatabasePinsWhatItReads(t *testing.T) {
	v := newPinnedView(t)
	ctx := t.Context()
	got, read, session, many := rawNode("got"), rawNode("read"), rawNode("session"), rawNode("many")
	for _, nd := range []ipld.Node{got, read, session, many} {
		defer v.stored(nd).Release()
	}

	_, err := v.view.Get(ctx, got.Cid())
	require.NoError(t, err)
	_, err = v.view.ReadBlock(ctx, read.Cid())
	require.NoError(t, err)
	_, err = v.view.Session(ctx).Get(ctx, session.Cid())
	require.NoError(t, err)
	for opt := range v.view.GetMany(ctx, []cid.Cid{many.Cid()}) {
		require.NoError(t, opt.Err)
	}
	for _, nd := range []ipld.Node{got, read, session, many} {
		require.True(t, v.pinned(nd.Cid()), "a block a database read is not pinned")
	}

	_, err = v.view.Get(ctx, got.Cid())
	require.NoError(t, err, "a block a database pins already is read again")
	require.NoError(t, v.view.Remove(ctx, got.Cid()))
	require.False(t, v.pinned(got.Cid()), "reading a block twice pinned it twice")
}

// A BLOCK A DATABASE COULD NOT READ IS NOT PINNED, nor held once the read gave up.
func TestABlockADatabaseCouldNotReadIsNotPinned(t *testing.T) {
	v := newPinnedView(t)
	absent := rawNode("absent").Cid()
	for name, read := range map[string]func(context.Context) error{
		"get": func(ctx context.Context) error {
			_, err := v.view.Get(ctx, absent)
			return err
		},
		"read": func(ctx context.Context) error {
			_, err := v.view.ReadBlock(ctx, absent)
			return err
		},
		"many": func(ctx context.Context) error {
			for opt := range v.view.GetMany(ctx, []cid.Cid{absent}) {
				return opt.Err
			}
			return context.Canceled
		},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		require.Error(t, read(ctx), name)
		cancel()
		require.False(t, v.pinned(absent), name)
	}
}

// A database over a store that is not the node's log syncs the node's blocks and
// pins apart, so its index never names a block a crash lost.
func TestADatabaseOverItsOwnStoreSyncsBlocksApart(t *testing.T) {
	node := mockPeer(t, peertest.Net(t))
	dag, err := node.DAG()
	require.NoError(t, err)
	view := newPinnedDAG(dag, node.Pins(), "db", dssync.MutexWrap(ds.NewMapDatastore()))
	syncer, ok := view.(BlockSyncer)
	require.True(t, ok, "a database over its own store left the node's blocks unsynced")
	require.NoError(t, view.Add(t.Context(), rawNode("synced")))
	require.NoError(t, syncer.SyncBlocks(t.Context()))
}
