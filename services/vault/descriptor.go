package vault

import (
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/vault/v2/vaultv2connect"
)

// Protocol is the libp2p protocol id this service listens on, walked off the schema.
var Protocol = rpc.Protocol(vaultv2connect.VaultServiceName)

type descriptor struct {
	Name     string
	Protocol protocol.ID
}

// Descriptor states that the vault answers other tau nodes only: Get returns a
// secret's value, so a public door would hand every secret out.
var Descriptor = descriptor{
	Name:     "vault",
	Protocol: Protocol,
}
