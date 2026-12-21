package auth

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/auth/client"
)

// Protocol is the libp2p protocol id this service listens on. It names the
// package's listener, not the one service mounted behind it.
var Protocol = client.Protocol

// Descriptor states that auth faces the internet: clients reach its door over its
// node's HTTP (door.go), and other tau nodes its protocol.
var Descriptor = service.Descriptor{
	Name:     service.Auth,
	Protocol: Protocol,
	Public:   true,
	// Its section is the cloud's: who may sign in is the same on every node.
	CloudWide: true,
}
