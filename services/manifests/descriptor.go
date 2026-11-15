package manifests

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1/manifestsv1connect"
)

// Protocol is the libp2p protocol id this service listens on: "/" plus the
// proto package with dots as slashes, walked off the schema rather than typed
// here.
var Protocol = rpc.Protocol(manifestsv1connect.ManifestsServiceName)

// Descriptor states that manifests answers other tau nodes only.
//
// IT MUST STAY THAT WAY. Every runtime value a project declares is here, and
// Publish moves what an environment runs. A public ingress would put "replace
// the code this project runs" on the internet behind whatever authorization
// this service does not have.
var Descriptor = service.Descriptor{
	Name:     service.Manifests,
	Protocol: Protocol,
}
