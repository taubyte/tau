package dns

import (
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
)

// node is one node an answer names: who it is, where clients reach it, the sockets
// it holds for the name asked, and how loaded placement says it is.
type node struct {
	Peer      string
	Addresses []string
	Sockets   []socket
	Load      float64
}

// socket is one name a client can open a connection to on a node, and the port.
type socket struct {
	Host      string
	Protocol  string
	Transport string
	Port      uint16
}

// Peers is who runs a service and where clients reach a node, as libp2p knows them:
// discovery for the first, what each node announces for the second.
type Peers interface {
	// Serving is every node discovery finds serving id.
	Serving(id protocol.ID) []node
	// Node is one node by peer id.
	Node(peer string) (node, bool)
}

// discovered is Peers over a node's libp2p discovery and peerstore.
type discovered struct{ h service.Host }

func (d discovered) Serving(id protocol.ID) []node {
	var out []node
	for _, p := range d.h.Find(id).Known() {
		if n, ok := d.of(p); ok {
			out = append(out, n)
		}
	}
	return out
}

func (d discovered) Node(id string) (node, bool) {
	p, err := libp2ppeer.Decode(id)
	if err != nil {
		return node{}, false
	}
	return d.of(p)
}

func (d discovered) of(p libp2ppeer.ID) (node, bool) {
	addrs := peer.ClientAddressesOf(d.h.Peer().Host(), p)
	if len(addrs) == 0 {
		return node{}, false
	}
	return node{Peer: p.String(), Addresses: addrs}, true
}
