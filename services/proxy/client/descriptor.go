// Package client is what a caller of the proxy needs of it: the name it runs
// under and what it says about itself.
package client

import "github.com/taubyte/tau/core/service"

// Name is what a node's config runs the proxy under.
const Name = service.Proxy

// Descriptor is what it says about itself.
var Descriptor = service.Descriptor{Name: Name}
