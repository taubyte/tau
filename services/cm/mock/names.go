package mock

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

var (
	// ErrNoZone is an allocation asked of a mock told no zone, as of a cm in a cloud
	// that names none.
	ErrNoZone = errors.New("mock: no zone to allocate names in")

	// ErrTaken is a name another project holds, said as cm says it so cm's client
	// reads it as cm's.
	ErrTaken = errors.New("cm: the name is another project's")

	// ErrNotGenerated is a name not under the asking project's label, or an ask for
	// no project, said as cm says it.
	ErrNotGenerated = errors.New("cm: the name is not the project's to ask for")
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

// names is c answering cm's allocator as cm does: each name checked, completed
// with the zone and held for the first project to ask, in order, so the names
// before a refused one stay held.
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
	id, err := uuid.Parse(req.Msg.GetProject())
	if err != nil || id == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%w: %q is not a project id", ErrNotGenerated, req.Msg.GetProject()))
	}
	project := id.String()
	out := make([]string, 0, len(req.Msg.GetNames()))
	for _, name := range req.Msg.GetNames() {
		name = normal(strings.TrimSpace(name))
		if !schema.IsGeneratedHostOf(name, project) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%w: %q", ErrNotGenerated, name))
		}
		fqdn := name + "." + n.c.zone
		holder, ok := n.c.held[fqdn]
		switch {
		case !ok:
			n.c.held[fqdn] = project
		case holder != project:
			return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%w: %s", ErrTaken, fqdn))
		}
		out = append(out, fqdn)
	}
	return connect.NewResponse(&cmv1.Allocation{Fqdns: out}), nil
}
