package instance

import (
	"strings"

	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
)

// tauProtocols is the prefix every protocol a tau service serves starts with
// (p2p/rpc.Protocol).
const tauProtocols = "/tau/"

// finder is how one service on this node finds another: the node's own p2p
// discovery, by the protocol it serves.
type finder struct{ node taupeer.Node }

func (f finder) Find(id protocol.ID) discovery.Resolver { return discovery.Find(f.node, id) }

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
