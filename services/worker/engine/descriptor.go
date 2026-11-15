package engine

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1/workerv1connect"
)

// Protocol is the libp2p protocol id this service listens on, walked off the
// schema rather than typed here.
var Protocol = rpc.Protocol(workerv1connect.WorkerServiceName)

// Descriptor states that a worker answers other tau nodes only. Internet requests
// arrive through a gateway, which matches routes and applies policy; a worker on
// the internet would be a second door with none of that.
var Descriptor = service.Descriptor{
	Name:     service.Worker,
	Protocol: Protocol,
}
