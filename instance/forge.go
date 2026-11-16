package instance

import (
	forge "github.com/taubyte/tau/services/forge/client"
	"github.com/taubyte/tau/services/forge/client/drivers"
)

// forgeRegistry is the forges the config declares, bound to their drivers.
func (n *Instance) forgeRegistry() (*forge.Registry, error) {
	return drivers.Registry(n.cfg.Forges)
}
