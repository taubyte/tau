package auth

import (
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// Protocol is the libp2p protocol id this service listens on, walked off the schema.
// It names the package's listener, not the one service mounted behind it.
var Protocol = rpc.Protocol(authv1connect.IdentityServiceName)

// Ingress states which side of the trust boundary a service is on.
type Ingress int

const (
	IngressNone Ingress = iota
	IngressPublic
)

// descriptor is auth's registry entry: name, protocol id and trust posture.
type descriptor struct {
	Name     string
	Protocol protocol.ID
	Ingress  Ingress
}

// Descriptor states that auth faces the internet: clients reach its door over its
// node's HTTP (door.go), and other tau nodes its protocol.
var Descriptor = descriptor{
	Name:     "auth",
	Protocol: Protocol,
	Ingress:  IngressPublic,
}
