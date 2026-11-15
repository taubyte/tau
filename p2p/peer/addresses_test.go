package peer

import (
	"testing"

	"github.com/libp2p/go-libp2p/core/host"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
)

// addrsOnly is a host that only answers what it is listening on. addresses asks
// nothing else of it, and a full fake would be nine methods nothing calls.
type addrsOnly struct {
	host.Host
	addrs []ma.Multiaddr
}

func (a addrsOnly) Addrs() []ma.Multiaddr { return a.addrs }

func listeningOn(t *testing.T, on ...string) addrsOnly {
	t.Helper()
	out := make([]ma.Multiaddr, 0, len(on))
	for _, s := range on {
		a, err := ma.NewMultiaddr(s)
		require.NoError(t, err)
		out = append(out, a)
	}
	return addrsOnly{addrs: out}
}

func TestWhatANodePublishesAsItsAddress(t *testing.T) {
	require.Equal(t, []string{"203.0.113.9"}, ClientAddresses(listeningOn(t,
		// Not an address with an IP in it: nothing a client can be handed.
		"/unix/tmp/tau.sock",
		// "Every address" is not an address. A client handed 0.0.0.0 has been
		// told nothing.
		"/ip4/0.0.0.0/tcp/4001",
		"/ip6/::/tcp/4001",
		// The same IP on two transports is one address.
		"/ip4/203.0.113.9/tcp/4001",
		"/ip4/203.0.113.9/udp/4001/quic-v1",
		// Present, and outranked.
		"/ip4/127.0.0.1/tcp/4001",
	)))
}

func TestLoopbackIsAnAnswerOnlyWhenThereIsNoOther(t *testing.T) {
	require.Equal(t, []string{"127.0.0.1", "::1"}, ClientAddresses(listeningOn(t, "/ip4/127.0.0.1/tcp/4001", "/ip6/::1/tcp/4001")))
	require.Empty(t, ClientAddresses(listeningOn(t, "/ip4/0.0.0.0/tcp/4001")), "every address is no address")
}
