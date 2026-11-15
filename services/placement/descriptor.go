package placement

import (
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
)

// Protocol is the libp2p protocol id this service listens on, walked off the schema.
var Protocol = rpc.Protocol(placementv1connect.PlacementServiceName)

type descriptor struct {
	Name     string
	Protocol protocol.ID
}

// Descriptor states that placement answers other tau nodes only: what runs where is
// the cloud's own business.
var Descriptor = descriptor{
	Name:     "placement",
	Protocol: Protocol,
}

// Deployment is how a worker's placement of a project environment is named: what a
// worker holds is compiled projects, one per deployment.
func Deployment(project, environment string) string { return project + "/" + environment }
