package engine

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/worker/client"
)

// Protocol is the libp2p protocol id this service listens on.
var Protocol = client.Protocol

// Descriptor states that a worker answers other tau nodes only. Internet requests
// arrive through a gateway, which matches routes and applies policy; a worker on
// the internet would be a second door with none of that.
var Descriptor = service.Descriptor{
	Name:     service.Worker,
	Protocol: Protocol,
}
