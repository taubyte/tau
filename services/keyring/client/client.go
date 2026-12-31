// Package client is how other services reach the keyring: its client, the
// protocol it answers on, and a service's secrets kept with their keys in it.
//
// A service keeps its secrets in a Store of its own -- mushql, kvdb, whatever it
// chooses -- sealed with symmetric keys it makes itself and names as its own
// architecture needs, stored in a ring of the keyring (services/keyring). The
// keyring holds those keys encrypted to its rings and never a secret; to use a key
// again, Secrets asks a threshold of its ring's peers for partial decryptions and
// combines them here. A key in use stays hot in memory for a while.
//
// A secret is kept sealed: the key, version, copy and ring it was sealed under, and
// the AES-GCM ciphertext (keyring's Sealed message), bound to its owner and name so
// it opens nowhere else.
//
// Rotation is the client's: once a ring newer than a key's exists, or less than a
// quarter of the key's lifetime is left, Secrets makes a new version of the key in a
// ring it chooses, re-encrypts the secrets sealed under it through Store.Replace,
// and releases each copy it moved them all off. It never deletes a key: the keyring
// does, once a released copy's lease passes with no use, or the copy expires. A key
// used from memory reaches the keyring again once every hot period, so the keyring
// sees it used.
package client

import (
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
)

// Protocol is the libp2p protocol id the keyring listens on, walked off the schema.
var Protocol = rpc.Protocol(keyringv1connect.KeyringServiceName)

// Client is the keyring as a client on a node reaches it: the nodes the node's
// discovery finds serving it, this one first when it runs a keyring, and one
// p2p/rpc client per node, opened on first use. The rings it has read are kept,
// since a ring never changes.
type Client struct {
	node  taupeer.Node
	mu    sync.Mutex
	conns map[peer.ID]*rpc.Client

	ringsMu sync.Mutex
	rings   map[string]*keyringv1.Ring
}

// New is the keyring as a client on n reaches it.
func New(n taupeer.Node) *Client {
	return &Client{node: n, conns: map[peer.ID]*rpc.Client{}, rings: map[string]*keyringv1.Ring{}}
}

// Known is the nodes discovery finds serving the keyring.
func (c *Client) Known() []peer.ID { return discovery.Find(c.node, Protocol).Known() }

// At is the keyring on the node id.
func (c *Client) At(id peer.ID) (keyringv1connect.KeyringServiceClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn, ok := c.conns[id]
	if !ok {
		var err error
		if conn, err = rpc.NewClient(c.node.Host(), id, Protocol); err != nil {
			return nil, err
		}
		c.conns[id] = conn
	}
	return keyringv1connect.NewKeyringServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
}

// Close closes every node's client opened. A later call opens them again.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, conn := range c.conns {
		conn.Close()
		delete(c.conns, id)
	}
	return nil
}
