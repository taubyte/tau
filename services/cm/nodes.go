package cm

import (
	"sync"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
)

// nodes is a client's streams to the cm nodes it asks, one per node, dialed on
// first use.
type nodes struct {
	host host.Host

	mu    sync.Mutex
	conns map[peer.ID]*rpc.Client
}

func newNodes(h host.Host) *nodes {
	return &nodes{host: h, conns: map[peer.ID]*rpc.Client{}}
}

func (n *nodes) conn(p peer.ID) (*rpc.Client, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	conn, ok := n.conns[p]
	if !ok {
		var err error
		if conn, err = rpc.NewClient(n.host, p, Protocol); err != nil {
			return nil, err
		}
		n.conns[p] = conn
	}
	return conn, nil
}

// Close releases every stream.
func (n *nodes) Close() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, conn := range n.conns {
		conn.Close()
		delete(n.conns, id)
	}
	return nil
}
