package discovery

import (
	"context"
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	taupeer "github.com/taubyte/tau/p2p/peer"
)

// found is what a node keeps the discovery of one protocol under.
type found struct{ id protocol.ID }

// finding is a node's discovery of one protocol, made on first ask.
type finding struct {
	once sync.Once
	r    Resolver
}

// Find is who serves id as node finds it: identify for the peers it is connected to,
// its routing for the ones it has not met, and itself first when it serves id. One
// discovery per protocol lives with the node, shared by everything on it that asks,
// and ends with it.
func Find(node taupeer.Node, id protocol.ID) Resolver {
	f := taupeer.Kept[finding](node, found{id})
	f.once.Do(func() {
		d, err := New(node.Context(), node.Host(), id, WithRouting(node.Discovery()))
		if err != nil {
			f.r = refused{err}
			return
		}
		f.r = d
	})
	return f.r
}

// refused is a protocol nothing can be found for, which says why whenever asked.
type refused struct{ err error }

func (r refused) Known() []peer.ID                              { return nil }
func (r refused) Any(context.Context) (peer.ID, error)          { return "", r.err }
func (r refused) Peers(context.Context, int) ([]peer.ID, error) { return nil, r.err }
func (refused) Failed(peer.ID)                                  {}
