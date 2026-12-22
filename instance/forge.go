package instance

import (
	forge "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/drivers"
)

// forgeRegistry is the forges the config declares, bound to their drivers.
func (n *Instance) forgeRegistry() (*forge.Registry, error) {
	return drivers.Registry(n.cfg.Forges)
}
