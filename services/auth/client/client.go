package client

import (
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
)

// Client is auth as a client on a node reaches it: the auth node the node's discovery
// names, the node itself when it runs auth.
type Client struct{ node taupeer.Node }

// New is auth as a client on n reaches it.
func New(n taupeer.Node) *Client { return &Client{node: n} }

// Links is the links auth keeps.
func (c *Client) Links() *Links { return &Links{reach: service.Reach(c.node, Protocol, linkDialer{})} }

// Identities is who callers are.
func (c *Client) Identities() *Identities {
	return &Identities{reach: service.Reach(c.node, Protocol, identityDialer{})}
}

// At is the auth node id.
func (c *Client) At(id libp2ppeer.ID) (*Remote, error) {
	return identityDialer{}.Dial(c.node.Host(), id)
}
