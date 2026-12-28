package client

import (
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
)

// watcher.go is where a reader finds the manifests nodes it caches answers through.

// discovered is the manifests nodes a node's discovery finds, the node first when
// it runs manifests.
type discovered struct{ node taupeer.Node }

func (d discovered) Found() ([]libp2ppeer.ID, error) {
	return service.Found(d.node, Protocol)
}

func (d discovered) Dial(id libp2ppeer.ID) (*Remote, error) {
	return dial(d.node.Host(), id)
}

func (d discovered) Retry() rpc.Retry { return rpc.RetryOf(d.node) }
