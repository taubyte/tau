package primitives

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/primitives/client"
)

// Protocol is the libp2p protocol id this service listens on.
var Protocol = client.Protocol

// Descriptor states that the primitives service answers other tau nodes only: a
// public ingress would let a stranger claim and acknowledge another project's jobs.
// Authorization is being a peer of the swarm.
var Descriptor = service.Descriptor{
	Name:     service.Primitives,
	Protocol: Protocol,
}
