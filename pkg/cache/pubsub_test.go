package cache

import (
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/network"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	cachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/cache/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cache/v1/cachev1connect"
)

const testProtocol = protocol.ID("/tau/cachetest/v2")

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// cluster is n nodes linked in one mock network, each serving testProtocol and
// finding the others serving it.
type cluster struct {
	nodes  []peer.Node
	copies []*Copies
	links  []*Pubsub
}

func newCluster(t *testing.T, n int) *cluster {
	t.Helper()
	ctx := t.Context()
	mn := peertest.Net(t)
	var all []libp2ppeer.ID
	c := &cluster{}
	for range n {
		p := mn.Mock(ctx)
		t.Cleanup(p.Close)
		c.nodes = append(c.nodes, p)
		all = append(all, p.ID())
	}
	require.NoError(t, mn.LinkAll())
	for i, p := range c.nodes {
		for _, o := range c.nodes[i+1:] {
			require.NoError(t, p.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: o.ID(), Addrs: o.Host().Addrs()}))
		}
	}
	for _, p := range c.nodes {
		cs := NewCopies()
		mux := http.NewServeMux()
		mux.Handle(cachev1connect.NewCacheSyncServiceHandler(cs, codec.Option()))
		srv, err := rpc.Listen(ctx, p.Host(), testProtocol, mux)
		require.NoError(t, err)
		t.Cleanup(func() { srv.Close() })
		l, err := Linked(ctx, p, testProtocol, cs)
		require.NoError(t, err)
		c.copies, c.links = append(c.copies, cs), append(c.links, l)
	}
	for _, p := range c.nodes {
		servicetest.Finds(t, p, testProtocol, all...)
	}
	return c
}

func (c *cluster) replica(t *testing.T, i int, name string) *Replicated {
	t.Helper()
	r, err := rpctest.Again(t, func() (*Replicated, error) {
		return Replicate(t.Context(), Replica{Name: name, Self: c.nodes[i].ID().String(), Links: c.links[i], Clock: wallClock{}, Resync: time.Hour})
	})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })
	c.copies[i].Hold(r)
	return r
}

func TestCopiesReachEachOtherOverPubsub(t *testing.T) {
	ctx := t.Context()
	c := newCluster(t, 3)
	a, b := c.replica(t, 0, "keys"), c.replica(t, 1, "keys")

	require.NoError(t, a.Put(ctx, "k1", []byte("v1")))
	require.Eventually(t, func() bool { return held(t, b, "k1") == "v1" }, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, b.Delete(ctx, "k1"))
	require.Eventually(t, func() bool { return held(t, a, "k1") == "" }, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, b.Put(ctx, "k2", []byte("v2")))
	require.Eventually(t, func() bool { return held(t, a, "k2") == "v2" }, 10*time.Second, 20*time.Millisecond)

	// A node that opens the cache later holds what was written before, deletes
	// included.
	late := c.replica(t, 2, "keys")
	require.Equal(t, "v2", held(t, late, "k2"))
	_, ok, err := late.Get(ctx, "k1")
	require.NoError(t, err)
	require.False(t, ok)

	// Another cache on the same nodes is apart from it.
	other := c.replica(t, 2, "other")
	keys, err := other.List(ctx, "")
	require.NoError(t, err)
	require.Empty(t, keys)
}

// Two services on one node each hold a copy, linked apart: each is handed what the
// other writes, and its own write handed back changes nothing.
func TestCopiesOnOneNodeReachEachOther(t *testing.T) {
	ctx := t.Context()
	c := newCluster(t, 1)
	a := c.replica(t, 0, "keys")
	beside := NewCopies()
	links, err := Linked(ctx, c.nodes[0], testProtocol, beside)
	require.NoError(t, err)
	b, err := Replicate(ctx, Replica{Name: "keys", Self: c.nodes[0].ID().String() + "/beside", Links: links, Clock: wallClock{}, Resync: time.Hour})
	require.NoError(t, err)
	t.Cleanup(func() { b.Close() })
	beside.Hold(b)

	require.NoError(t, a.Put(ctx, "k", []byte("from a")))
	require.Eventually(t, func() bool { return held(t, b, "k") == "from a" }, 10*time.Second, 20*time.Millisecond)
	require.NoError(t, b.Put(ctx, "k", []byte("from b")))
	require.Eventually(t, func() bool { return held(t, a, "k") == "from b" }, 10*time.Second, 20*time.Millisecond)
	require.Equal(t, "from b", held(t, b, "k"), "its own write handed back undid it")
}

func TestACopyIsAskedOfTheNodesHoldingIt(t *testing.T) {
	ctx := t.Context()
	c := newCluster(t, 2)
	a := c.replica(t, 0, "keys")
	require.NoError(t, a.Put(ctx, "k", []byte("v")))

	// A node that holds no copy says so, and is no error.
	ws, err := rpctest.Again(t, func() ([]*cachev1.Write, error) { return c.links[1].Pull(ctx, "nobody holds this") })
	require.NoError(t, err)
	require.Empty(t, ws)
	conn, err := rpc.NewClient(c.nodes[1].Host(), c.nodes[0].ID(), testProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	copies := cachev1connect.NewCacheSyncServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	sent := 0
	err = rpctest.Sent(t, func() error {
		stream, err := copies.Copy(ctx, connect.NewRequest(&cachev1.CopyRequest{Cache: "nobody holds this"}))
		if err != nil {
			return err
		}
		defer stream.Close()
		for stream.Receive() {
			sent++
		}
		return stream.Err()
	})
	require.Zero(t, sent, "a node that holds no copy sent one")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// Released, it answers for it no more.
	c.copies[0].Release("keys")
	ws, err = rpctest.Again(t, func() ([]*cachev1.Write, error) { return c.links[1].Pull(ctx, "keys") })
	require.NoError(t, err)
	require.Empty(t, ws)

	// Nodes found but none answering is an error; none found is not.
	const silent = protocol.ID("/tau/silent/v2")
	c.nodes[0].Host().SetStreamHandler(silent, func(s network.Stream) { s.Reset() })
	servicetest.Finds(t, c.nodes[1], silent, c.nodes[0].ID())
	gone := &Pubsub{node: c.nodes[1], protocol: silent, topic: Topic(silent)}
	_, err = gone.Pull(ctx, "keys")
	require.Error(t, err)
	alone := &Pubsub{node: c.nodes[1], protocol: "/tau/nobody/v2", topic: Topic("/tau/nobody/v2")}
	ws, err = alone.Pull(ctx, "keys")
	require.NoError(t, err)
	require.Empty(t, ws)
}
