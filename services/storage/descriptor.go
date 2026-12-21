package storage

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/storage/client"
)

var Protocol = client.Protocol

// Descriptor is the role a node runs this as. p2p only: no peer outside the swarm
// reaches it, and any peer inside may read and write any project's bytes, as for
// manifests, secrets and database.
var Descriptor = service.Descriptor{
	Name:     service.Storage,
	Protocol: Protocol,
}
