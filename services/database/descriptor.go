package database

import (
	"github.com/taubyte/tau/core/service"
	dbclient "github.com/taubyte/tau/services/database/client"
)

// Descriptor states that the database service answers other tau nodes only: it holds
// every project's data. Authorization is being a peer of the swarm, as for manifests and
// secrets.
var Descriptor = service.Descriptor{
	Name:     service.Database,
	Protocol: dbclient.Protocol,
}
