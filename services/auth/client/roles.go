// Package client is how other services reach auth: its protocol, the roles it grants,
// a link's credentials, and who a caller is.
package client

import (
	"errors"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// Protocol is the libp2p protocol id auth listens on.
var Protocol = rpc.Protocol(authv1connect.IdentityServiceName)

// ErrNoCredentials is a link auth keeps no credentials for.
var ErrNoCredentials = errors.New("orgs: no credentials are kept for that link")

// Role is a member's role in an org or a space; a higher one allows all a lower one
// does. Its values are OrgRole's on the wire.
type Role int

const (
	None Role = iota
	Viewer
	Contributor
	Admin
	Owner
)

var roleNames = []string{"", "viewer", "contributor", "admin", "owner"}

func (r Role) String() string { return roleNames[r] }
