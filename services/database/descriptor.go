package database

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/database/v1/databasev1connect"
)

// Protocol is the libp2p protocol id this service listens on, walked off the schema.
var Protocol = rpc.Protocol(databasev1connect.DatabaseServiceName)

// Descriptor states that the database service answers other tau nodes only: it holds
// every project's data. Authorization is swarm membership, as for manifests and
// secrets.
var Descriptor = service.Descriptor{
	Name:     service.Database,
	Protocol: Protocol,
	Needs:    []string{service.CM},
}
