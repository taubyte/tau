package discovery_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
)

// A node serving the protocol is its own first answer, ahead of the peers it finds,
// and no answer once it stops.
func TestANodeServingTheProtocolIsItsOwnFirstAnswer(t *testing.T) {
	other, h := newHost(t), rpc.Self(newHost(t))
	serve(t, other)
	connectHosts(t, h, other)

	d := newDiscovery(t, h)
	require.Eventually(t, func() bool { return slices.Contains(d.Known(), other.ID()) }, 5*time.Second, tick)
	require.Equal(t, []peer.ID{other.ID()}, d.Known(), "a node not serving it is not named")

	srv, err := rpc.Listen(t.Context(), h, testProtocol, http.NewServeMux())
	require.NoError(t, err)
	require.Equal(t, []peer.ID{h.ID(), other.ID()}, d.Known())
	pid, err := d.Any(t.Context())
	require.NoError(t, err)
	require.Equal(t, h.ID(), pid)

	require.NoError(t, srv.Close())
	require.Equal(t, []peer.ID{other.ID()}, d.Known())
}

func TestANodeAloneServingTheProtocolFindsItselfAtOnce(t *testing.T) {
	h := rpc.Self(newHost(t))
	srv, err := rpc.Listen(t.Context(), h, testProtocol, http.NewServeMux())
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })

	pid, err := newDiscovery(t, h).Any(within(t, 200*time.Millisecond))
	require.NoError(t, err)
	require.Equal(t, h.ID(), pid)
}
