package cm

import (
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/core/service"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// Name is the service's name, in a node's service list and in discovery.
const Name = service.CM

// Protocol is the libp2p protocol the service answers on.
var Protocol protocol.ID = cmclient.Protocol

// Descriptor names the service the way every v2 service names itself.
// Its section is the cloud's, carried by every node: every node serving a public
// name takes its certificates from cm.
var Descriptor = service.Descriptor{Name: Name, Protocol: Protocol, CloudWide: true}
