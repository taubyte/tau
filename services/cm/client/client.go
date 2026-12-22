package client

import (
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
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
func (c *Client) Domains() *Domains { return &Domains{connsOf(c.node)} }

// Generated is each deployment's generated domain, assigned by whichever cm node
// answers.
func (c *Client) Generated() *Generated { return &Generated{connsOf(c.node)} }

// Srv is each proxy's SRV id, assigned by whichever cm node answers.
func (c *Client) Srv() *Srv { return &Srv{connsOf(c.node)} }

// Kept is the certificates cm keeps, without their keys, read of whichever cm node
// answers.
func (c *Client) Kept() *Kept { return &Kept{connsOf(c.node)} }

// found is the cm nodes n's discovery finds, n first when it runs cm.
func found(n taupeer.Node) []peer.ID { return discovery.Find(n, Protocol).Known() }
