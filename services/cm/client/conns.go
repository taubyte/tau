package client

import (
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
)

// conns is one stream to each cm node a client has called.
type conns struct {
	node taupeer.Node

	mu   sync.Mutex
	held map[peer.ID]*rpc.Client
}

func connsOf(n taupeer.Node) *conns { return &conns{node: n, held: map[peer.ID]*rpc.Client{}} }

// to is the stream to p, opened on the first call.
func (c *conns) to(p peer.ID) (*rpc.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conn, ok := c.held[p]; ok {
		return conn, nil
	}
	conn, err := rpc.NewClient(c.node.Host(), p, Protocol)
	if err != nil {
		return nil, err
	}
	c.held[p] = conn
	return conn, nil
}

// Close releases every stream.
func (c *conns) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, conn := range c.held {
		conn.Close()
		delete(c.held, id)
	}
	return nil
}
