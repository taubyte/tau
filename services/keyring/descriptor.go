package keyring

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/keyring/client"
)

// Protocol is the libp2p protocol id this service listens on.
var Protocol = client.Protocol

// Namespace is the raft group the keyring's nodes keep their rings and stored keys in.
const Namespace = "/tau/keyring/v1"

// Descriptor states that the keyring answers other tau nodes only.
var Descriptor = service.Descriptor{
	Name:     service.Keyring,
	Protocol: Protocol,
}
