package secrets

import (
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
)

// KeyringProtocol is the protocol the keyring serves, walked off its schema.
var KeyringProtocol = rpc.Protocol(keyringv1connect.KeyringServiceName)

// Nodes is how a client reaches the keyring: the nodes discovery finds serving it,
// and the keyring on one of them.
type Nodes interface {
	Known() []peer.ID
	At(id peer.ID) (keyringv1connect.KeyringServiceClient, error)
	Close() error
}

// Local is a keyring running beside its client, which the client calls with no
// stream.
type Local interface {
	Client() keyringv1connect.KeyringServiceClient
}

// OnHost reaches the keyring from h: the nodes libp2p discovery finds serving it,
// this node's own keyring called directly when it runs one, and one p2p/rpc client
// per other node, opened on first use.
func OnHost(h service.Host) Nodes {
	return &onHost{h: h, open: map[peer.ID]*rpc.Client{}}
}

type onHost struct {
	h    service.Host
	mu   sync.Mutex
	open map[peer.ID]*rpc.Client
}

func (n *onHost) Known() []peer.ID { return n.h.Find(KeyringProtocol).Known() }

func (n *onHost) At(id peer.ID) (keyringv1connect.KeyringServiceClient, error) {
	if id == n.h.Peer().ID() {
		if local, ok := service.Local[Local](n.h, KeyringProtocol); ok {
			return local.Client(), nil
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	c, ok := n.open[id]
	if !ok {
		var err error
		if c, err = rpc.NewClient(n.h.Peer().Host(), id, KeyringProtocol); err != nil {
			return nil, err
		}
		n.open[id] = c
	}
	return keyringv1connect.NewKeyringServiceClient(c.HTTP(), c.URL(), codec.Option()), nil
}

func (n *onHost) Close() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, c := range n.open {
		c.Close()
		delete(n.open, id)
	}
	return nil
}
