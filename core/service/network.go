package service

import (
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
)

// Network is what a client reaches a service over, the same for a service on a node
// and for a program that only calls one, such as taucorder: the peer it calls from,
// who serves a protocol, and how long a call waits for one to answer. A Host is one.
type Network interface {
	Peer() peer.Node
	Find(id protocol.ID) discovery.Resolver
	Retry() rpc.Retry
}

var _ Network = Host(nil)

// Calling is the Network of a program that only calls: its peer, finding the nodes
// that serve a protocol with found.
func Calling(p peer.Node, found Finder, retry rpc.Retry) Network {
	return calling{node: p, served: NewServed(p.Host(), found, retry)}
}

type calling struct {
	node   peer.Node
	served *Served
}

func (c calling) Peer() peer.Node                        { return c.node }
func (c calling) Find(id protocol.ID) discovery.Resolver { return c.served.Find(id) }
func (c calling) Retry() rpc.Retry                       { return c.served.Retry() }
