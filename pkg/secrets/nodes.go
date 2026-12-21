package secrets

import (
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
)

// Nodes is how a client reaches the keyring: the nodes discovery finds serving it,
// and the keyring on one of them. The keyring's client is one.
type Nodes interface {
	Known() []peer.ID
	At(id peer.ID) (keyringv1connect.KeyringServiceClient, error)
	Close() error
}
