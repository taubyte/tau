package mock

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
)

var (
	// ErrNoZone is an allocation asked of a mock told no zone, as of a cm in a cloud
	// that names none.
	ErrNoZone = errors.New("mock: no zone to allocate names in")

	// ErrTaken is a name another project holds, said as cm says it so cm's client
	// reads it as cm's.
	ErrTaken = errors.New("cm: the name is another project's")
)

// Zone is the zone the mock allocates generated names in.
func (c *CM) Zone(zone string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.zone = normal(zone)
}

// Hold makes fqdn project's, as a project that asked for it first.
func (c *CM) Hold(fqdn, project string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held[normal(fqdn)] = project
}

// Held is the project holding fqdn, empty for one nobody asked for.
func (c *CM) Held(fqdn string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held[normal(fqdn)]
}

// names is c answering cm's allocator: each name completed with the zone, the
// first project to ask holding it.
type names struct{ c *CM }

var _ cmv1connect.AllocatorServiceHandler = names{}

func (n names) Allocate(_ context.Context, req *connect.Request[cmv1.AllocateRequest]) (*connect.Response[cmv1.Allocation], error) {
	n.c.mu.Lock()
	defer n.c.mu.Unlock()
	switch {
	case n.c.failing != nil:
		return nil, connect.NewError(connect.CodeUnavailable, n.c.failing)
	case n.c.zone == "":
		return nil, connect.NewError(connect.CodeUnimplemented, ErrNoZone)
	}
	project := req.Msg.GetProject()
	out := make([]string, 0, len(req.Msg.GetNames()))
	for _, name := range req.Msg.GetNames() {
		fqdn := normal(name) + "." + n.c.zone
		if holder, ok := n.c.held[fqdn]; ok && holder != project {
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%w: %s", ErrTaken, fqdn))
		}
		out = append(out, fqdn)
	}
	for _, fqdn := range out {
		n.c.held[fqdn] = project
	}
	return connect.NewResponse(&cmv1.Allocation{Fqdns: out}), nil
}
