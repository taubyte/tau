// Package client is how other services reach the keyring: its client and the
// protocol it answers on.
package client

import (
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
)

// Protocol is the libp2p protocol id the keyring listens on, walked off the schema.
var Protocol = rpc.Protocol(keyringv1connect.KeyringServiceName)

// Client is the keyring as a client on a node reaches it: the nodes the node's
// discovery finds serving it, this one first when it runs a keyring, and one
// p2p/rpc client per node, opened on first use.
type Client struct {
	node taupeer.Node
	mu   sync.Mutex
	open map[peer.ID]*rpc.Client
}

// New is the keyring as a client on n reaches it.
func New(n taupeer.Node) *Client {
	return &Client{node: n, open: map[peer.ID]*rpc.Client{}}
}

// Known is the nodes discovery finds serving the keyring.
func (c *Client) Known() []peer.ID { return discovery.Find(c.node, Protocol).Known() }

// At is the keyring on the node id.
func (c *Client) At(id peer.ID) (keyringv1connect.KeyringServiceClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn, ok := c.open[id]
	if !ok {
		var err error
		if conn, err = rpc.NewClient(c.node.Host(), id, Protocol); err != nil {
			return nil, err
		}
		c.open[id] = conn
	}
	return keyringv1connect.NewKeyringServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
}

// Close closes every node's client opened.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, conn := range c.open {
		conn.Close()
		delete(c.open, id)
	}
	return nil
}
