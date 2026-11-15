package placement

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
)

// Protocol is the libp2p protocol id this service listens on, walked off the schema.
var Protocol = rpc.Protocol(placementv1connect.PlacementServiceName)

// Descriptor states that placement answers other tau nodes only: what runs where is
// the cloud's own business.
var Descriptor = service.Descriptor{
	Name:     service.Placement,
	Protocol: Protocol,
	Needs:    []string{service.Stats},
}

// Deployment is how a worker's placement of a project environment is named: what a
// worker holds is compiled projects, one per deployment.
func Deployment(project, environment string) string { return project + "/" + environment }
