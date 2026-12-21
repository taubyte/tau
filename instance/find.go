package instance

import (
	"strings"

	"github.com/taubyte/tau/p2p/discovery"
)

// tauProtocols is the prefix every protocol a tau service serves starts with
// (p2p/rpc.Protocol).
const tauProtocols = "/tau/"

// advertise publishes every tau protocol this node serves, so a node that has never
// connected to it finds it through routing. Connected peers learn the same from
// identify without it.
func (n *Instance) advertise() {
	for _, id := range n.Host().Mux().Protocols() {
		if strings.HasPrefix(string(id), tauProtocols) {
			discovery.Advertise(n.Context(), n.Node.Discovery(), id)
		}
	}
}
