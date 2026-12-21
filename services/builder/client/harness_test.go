package client

import (
	"net/http"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/protocol"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1/builderv1connect"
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

// newNode is a node on mn, found by the others' discovery once it serves.
func newNode(t *testing.T, mn *peer.Mocknet) peer.Node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	return p
}

// serveBuilder serves b on n, as a builder does.
func serveBuilder(t *testing.T, n peer.Node, b *aBuilder) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(builderv1connect.NewBuilderServiceHandler(b, codec.Option()))
	serve(t, n.Host(), Protocol, mux)
}
