package peer

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/ipfs/go-datastore"
	peercore "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/p2p/keypair"
)

func scopeOf(t testing.TB, n Node, name string) Node {
	t.Helper()
	s, err := n.Scope(name)
	require.NoError(t, err)
	return s
}

func TestAScopeKeepsAStoreOfItsOwn(t *testing.T) {
	ctx := t.Context()
	n := testNet(t).Mock(ctx)
	defer n.Close()

	storage, registry := scopeOf(t, n, "storage"), scopeOf(t, n, "registry")
	require.Same(t, storage, scopeOf(t, n, "storage"), "a name is one scope")

	key := datastore.NewKey("/a/key")
	require.NoError(t, storage.Store().Put(ctx, key, []byte("storage's")))
	for name, other := range map[string]Node{"registry": registry, "the node": n} {
		has, err := other.Store().Has(ctx, key)
		require.NoError(t, err)
		require.False(t, has, "%s reads what storage keeps", name)
	}
	require.NoError(t, n.Store().Put(ctx, key, []byte("the node's")))
	got, err := storage.Store().Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, []byte("storage's"), got)

	require.NotSame(t, dagOf(t, storage), dagOf(t, registry))
	require.True(t, dagOf(t, storage).BlockLog() == storage.Store(), "a scope's blocks are not in its store")
}

func TestAScopeIsNamedByADirectory(t *testing.T) {
	n := testNet(t).Mock(t.Context())
	defer n.Close()
	for _, name := range []string{"", ".", "..", "a/b", `a\b`} {
		_, err := n.Scope(name)
		require.Error(t, err, "%q", name)
	}
}

func TestAScopeIsKeptUnderTheNodesRoot(t *testing.T) {
	root, key := t.TempDir(), keypair.NewRaw()
	open := func() Node {
		n, err := New(t.Context(), root, key, nil, []string{"/ip4/127.0.0.1/tcp/0"}, nil, true, false)
		require.NoError(t, err)
		return n
	}
	n := open()
	k := datastore.NewKey("/kept")
	require.NoError(t, scopeOf(t, n, "storage").Store().Put(t.Context(), k, []byte("v")))
	n.Close()
	require.DirExists(t, filepath.Join(root, "storage", "datastore"))

	n = open()
	defer n.Close()
	got, err := scopeOf(t, n, "storage").Store().Get(t.Context(), k)
	require.NoError(t, err)
	require.Equal(t, []byte("v"), got)
}

// A scope's blocks are exchanged on its own bitswap: the same scope on another node
// fetches them, another scope there and the node's own DAG never see them asked for.
// Each DAG here is made after its node connected.
func TestAScopesBlocksAreExchangedOnItsOwnBitswap(t *testing.T) {
	ctx := t.Context()
	mn := testNet(t)
	x, y := mn.Mock(ctx), mn.Mock(ctx)
	defer x.Close()
	defer y.Close()
	require.NoError(t, mn.LinkAll())
	require.NoError(t, y.Host().Connect(ctx, peercore.AddrInfo{ID: x.ID(), Addrs: x.Host().Addrs()}))

	content := strings.Repeat("kept by storage ", 30000)
	nd, err := dagOf(t, scopeOf(t, x, "storage")).AddFile(ctx, strings.NewReader(content), nil)
	require.NoError(t, err)
	require.Contains(t, x.Host().Mux().Protocols(), protocol.ID("/tau/storage/ipfs/bitswap/1.2.0"))

	require.Equal(t, content, read(t, dagOf(t, scopeOf(t, y, "storage")), nd.Cid(), 10*time.Second))

	for name, other := range map[string]Node{"registry": scopeOf(t, y, "registry"), "the node": y} {
		short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_, err := dagOf(t, other).Get(short, nd.Cid())
		cancel()
		require.Error(t, err, "%s fetched storage's block", name)
	}
}

func read(t *testing.T, dag *DAGService, c cid.Cid, within time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), within)
	defer cancel()
	r, err := dag.GetFile(ctx, c)
	require.NoError(t, err)
	defer r.Close()
	var buf bytes.Buffer
	_, err = io.Copy(&buf, r)
	require.NoError(t, err)
	return buf.String()
}

func TestAScopeClosesWithItsNode(t *testing.T) {
	n := testNet(t).Mock(t.Context())
	s := scopeOf(t, n, "storage")
	dagOf(t, s)
	n.Close()
	_, err := s.DAG()
	require.ErrorIs(t, err, errorClosed)
	_, err = n.Scope("registry")
	require.ErrorIs(t, err, errorClosed)
}
