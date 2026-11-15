package primitives

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1/primitivesv1connect"
)

// Protocol is the libp2p protocol id this service listens on, walked off the schema.
var Protocol = rpc.Protocol(primitivesv1connect.PrimitivesServiceName)

// Descriptor states that the primitives service answers other tau nodes only: a
// public ingress would let a stranger claim and acknowledge another project's jobs.
// Authorization is swarm membership.
var Descriptor = service.Descriptor{
	Name:     service.Primitives,
	Protocol: Protocol,
	Needs:    []string{service.CM},
}
