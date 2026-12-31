package kvdb

import (
	"context"
	"testing"

	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/query"
	logging "github.com/ipfs/go-log/v2"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

func keysUnder(t *testing.T, node peer.Node, path string) int {
	t.Helper()

	res, err := node.Store().Query(context.Background(), query.Query{
		Prefix: ds.NewKey("crdt/" + path).String(), KeysOnly: true,
	})
	require.NoError(t, err)
	defer res.Close()

	held := 0
	for entry := range res.Next() {
		require.NoError(t, entry.Error)
		held++
	}
	return held
}

func TestDestroyRemovesOnlyThisDatabase(t *testing.T) {
	mn := peertest.Net(t)
	logger := logging.Logger("test")
	node := mockPeer(t, mn)
	f := opener{node}

	opened, err := f.New(logger, "databases/shop/prod/kv/QmGoing", 10)
	require.NoError(t, err)

	staying, err := f.New(logger, "databases/shop/prod/kv/QmStaying", 10)
	require.NoError(t, err)

	ctx := t.Context()
	for i, db := range []*kvDatabase{opened, staying} {
		require.NoError(t, db.Put(ctx, "k", []byte{byte(i)}))
	}

	require.NotZero(t, keysUnder(t, node, "databases/shop/prod/kv/QmGoing"))
	before := keysUnder(t, node, "databases/shop/prod/kv/QmStaying")
	require.NotZero(t, before)

	require.NoError(t, opened.Destroy(ctx))

	require.Zero(t, keysUnder(t, node, "databases/shop/prod/kv/QmGoing"),
		"this node still holds a database it let go of")
	require.Equal(t, before, keysUnder(t, node, "databases/shop/prod/kv/QmStaying"),
		"letting go of one database took another's bytes with it")

	again, err := f.New(logger, "databases/shop/prod/kv/QmGoing", 10)
	require.NoError(t, err)
	require.NotSame(t, opened, again)
	again.Close()
	staying.Close()
}

// pinnedBy is every block the database at path pins on node.
func pinnedBy(t *testing.T, node peer.Node, path string) []peer.Pin {
	t.Helper()
	all, err := node.Pins().List(t.Context())
	require.NoError(t, err)
	var out []peer.Pin
	for _, p := range all {
		if p.Ref == path {
			out = append(out, p)
		}
	}
	return out
}

// A DATABASE'S BLOCKS ARE PINNED IN ITS NAME, one block a pin, and only the node's
// collector deletes them: a database destroyed lets go of its pins, and the next
// collection takes its blocks and no other database's.
func TestADatabasesBlocksArePinnedUntilItIsDestroyed(t *testing.T) {
	mn := peertest.Net(t)
	logger := logging.Logger("test")
	node := mockPeer(t, mn)
	f := opener{node}
	ctx := t.Context()

	going, err := f.New(logger, "databases/shop/prod/kv/QmGoing", 10)
	require.NoError(t, err)
	staying, err := f.New(logger, "databases/shop/prod/kv/QmStaying", 10)
	require.NoError(t, err)
	defer staying.Close()
	for i, db := range []*kvDatabase{going, staying} {
		require.NoError(t, db.Put(ctx, "k", []byte{byte(i)}))
	}

	gone, kept := pinnedBy(t, node, going.path), pinnedBy(t, node, staying.path)
	require.NotEmpty(t, gone, "a database wrote a block and pinned nothing")
	require.NotEmpty(t, kept)
	for _, p := range append(append([]peer.Pin(nil), gone...), kept...) {
		require.Equal(t, peer.Block, p.Kind, "a database's block holds links no decoder reads")
	}
	dag, err := node.DAG()
	require.NoError(t, err)
	_, err = node.Collect(ctx)
	require.NoError(t, err)
	for _, p := range gone {
		has, err := dag.HasBlock(ctx, p.Cid)
		require.NoError(t, err)
		require.True(t, has, "a collection took a block a database pins")
	}

	require.NoError(t, going.Destroy(ctx))
	require.Empty(t, pinnedBy(t, node, going.path), "a destroyed database kept its pins")
	_, err = node.Collect(ctx)
	require.NoError(t, err)
	for _, p := range gone {
		has, err := dag.HasBlock(ctx, p.Cid)
		require.NoError(t, err)
		require.False(t, has, "a destroyed database's block outlived the collection")
	}
	for _, p := range kept {
		has, err := dag.HasBlock(ctx, p.Cid)
		require.NoError(t, err)
		require.True(t, has, "destroying one database took another's block")
	}
	got, err := staying.Get(ctx, "k")
	require.NoError(t, err)
	require.Equal(t, []byte{1}, got)
}
