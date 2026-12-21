package client

import (
	"fmt"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
)

// watcher.go is where a reader finds the manifests nodes it caches answers through.

// ErrNoManifests is a reader that finds no manifests node to read through.
var ErrNoManifests = fmt.Errorf("%w: %s", service.ErrNoneRuns, Descriptor.Name)

// discovered is the manifests nodes a node's finder knows of, other than the node.
type discovered struct{ h service.Host }

func (d discovered) Found() ([]libp2ppeer.ID, error) {
	return service.Found(d.h, Protocol)
}

func (d discovered) Dial(id libp2ppeer.ID) (*Client, error) {
	return NewClient(d.h.Peer().Host(), id)
}
