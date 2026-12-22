package client

import (
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
)

// Client is cm as a client on a node reaches it: the cm nodes the node's discovery
// finds, the node itself first when it runs cm.
type Client struct{ node taupeer.Node }

// New is cm as a client on n reaches it.
func New(n taupeer.Node) *Client { return &Client{node: n} }

// Settings is the region's settings, read from the cm discovery names first.
func (c *Client) Settings() *Settings {
	return &Settings{reach: service.Reach(c.node, Protocol, sources{}), now: time.Now}
}

// Domains is cm's domain claims, made of whichever cm node answers.
func (c *Client) Domains() *Domains {
	return &Domains{node: c.node, conns: map[peer.ID]*rpc.Client{}}
}

// found is the cm nodes n's discovery finds, n first when it runs cm.
func found(n taupeer.Node) []peer.ID { return discovery.Find(n, Protocol).Known() }
