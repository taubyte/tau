package manifests

import (
	"context"

	"github.com/taubyte/tau/pkg/protocolcache"
)

// kept.go is the reads a node caches manifests' answers to.

type hostRead struct{ fqdn string }

func (r hostRead) From(ctx context.Context, c *Client, b protocolcache.Bind) (hostAnswer, bool, error) {
	return c.resolveHostAs(ctx, r.fqdn, b)
}

type viewRead struct{ project, environment, destination string }

func (r viewRead) From(ctx context.Context, c *Client, b protocolcache.Bind) (ViewPointer, bool, error) {
	return c.resolveViewAs(ctx, r.project, r.environment, r.destination, b)
}

type assignedRead struct{ destination string }

func (r assignedRead) From(ctx context.Context, c *Client, b protocolcache.Bind) ([]Assignment, bool, error) {
	return c.assignedAs(ctx, r.destination, b)
}
