package keyring

import (
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
)

// Protocol is the libp2p protocol id this service listens on, walked off the schema.
var Protocol = rpc.Protocol(keyringv1connect.KeyringServiceName)

// Namespace is the raft group the keyring's nodes keep their rings and stored keys in.
const Namespace = "/tau/keyring/v1"

type descriptor struct {
	Name     string
	Protocol protocol.ID
}

// Descriptor states that the keyring answers other tau nodes only.
var Descriptor = descriptor{
	Name:     "keyring",
	Protocol: Protocol,
}
