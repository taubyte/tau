package peer

import (
	"github.com/libp2p/go-libp2p/core/host"
	manet "github.com/multiformats/go-multiaddr/net"
)

// ClientAddresses is where clients reach a host: the IPs it listens on, which is
// not where the fleet dials it (the peerstore's). Loopback only when nothing else
// is available, so a node with a real address never publishes 127.0.0.1, while a
// loopback-only development cloud still resolves.
func ClientAddresses(h host.Host) []string {
	seen := map[string]bool{}
	var routable, loopback []string
	for _, a := range h.Addrs() {
		ip, err := manet.ToIP(a)
		if err != nil {
			// Not an address with an IP in it: a unix socket, a circuit relay.
			continue
		}
		// 0.0.0.0 AND :: ARE NOT ADDRESSES, they are "every address".
		if ip.IsUnspecified() {
			continue
		}
		s := ip.String()
		if seen[s] {
			continue
		}
		seen[s] = true
		if ip.IsLoopback() {
			loopback = append(loopback, s)
			continue
		}
		routable = append(routable, s)
	}
	if len(routable) > 0 {
		return routable
	}
	return loopback
}
