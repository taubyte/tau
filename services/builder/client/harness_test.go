package client

import (
	"net/http"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
)

func newMocknet(t testing.TB) mocknet.Mocknet {
	t.Helper()
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	return mn
}

func newHost(t testing.TB, mn mocknet.Mocknet) host.Host {
	t.Helper()
	h, err := mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())
	return h
}

func serve(t testing.TB, h host.Host, id protocol.ID, handler http.Handler) {
	t.Helper()
	srv, err := rpc.Listen(t.Context(), h, id, handler)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
}

// instance is a host whose discovery names the peers it was told.
type instance struct {
	peer.Node
	*service.Served
	finding named
}

func newInstance(t *testing.T, mn *peer.Mocknet, found ...libp2ppeer.ID) *instance {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	i := &instance{Node: p, finding: found}
	i.Served = service.NewServed(p.Host(), &i.finding)
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	return i
}

func (i *instance) Peer() peer.Node          { return i.Node }
func (*instance) Running() []service.Running { return nil }
func (*instance) Config(any) error           { return nil }
func (*instance) Root() string               { return "" }
func (*instance) Cloud() string              { return "test" }
func (*instance) Region() string             { return "" }
func (*instance) Now() time.Time             { return time.Now() }

// named is a finder that finds these nodes for every protocol.
type named []libp2ppeer.ID

func (n *named) Find(protocol.ID) discovery.Resolver { return discovery.Static(*n...) }
