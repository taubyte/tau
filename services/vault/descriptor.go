package vault

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/vault/client"
)

// Descriptor states that the vault answers other tau nodes only: Get returns a
// secret's value, so a public door would hand every secret out.
var Descriptor = service.Descriptor{
	Name:     service.Vault,
	Protocol: client.Protocol,
}
