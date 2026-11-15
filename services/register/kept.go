package register

import (
	"context"

	"github.com/taubyte/tau/pkg/protocolcache"
	pkgregister "github.com/taubyte/tau/pkg/register"
)

// kept.go is the reads a node caches the register's answers to.

type hostRead struct{ fqdn string }

func (r hostRead) From(ctx context.Context, c *Client, b protocolcache.Bind) (hostAnswer, bool, error) {
	return c.resolveHostAs(ctx, r.fqdn, b)
}

type viewRead struct{ project, environment, destination string }

func (r viewRead) From(ctx context.Context, c *Client, b protocolcache.Bind) (pkgregister.ViewPointer, bool, error) {
	return c.resolveViewAs(ctx, r.project, r.environment, r.destination, b)
}
