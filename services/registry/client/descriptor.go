package client

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1/registryv1connect"
)

// Protocol is the libp2p protocol id the registry listens on.
var Protocol = rpc.Protocol(registryv1connect.RegistryServiceName)

// Descriptor states that the registry answers other tau nodes only: builders keep
// what they made in it, and workers read what they run from it.
var Descriptor = service.Descriptor{
	Name:     service.Registry,
	Protocol: Protocol,
}
