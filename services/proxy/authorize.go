package proxy

import (
	"context"
	"errors"
	"fmt"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	worker "github.com/taubyte/tau/services/worker/client"
)

// The authorizer is asked once per connection, before it is forwarded or routed, so it
// guards both. An authorizer that could not be run refuses the connection: a guard
// that fails open is a guard nothing can count on.

// ErrRefusedByAuthorizer is an authorizer that decided the connection is not carried.
var ErrRefusedByAuthorizer = errors.New("proxy: the authorizer refused the connection")

// authorized says whether this connection may be carried, asking the proxy's
// authorizer, in the compiled project proj, when it names one.
func (s *Service) authorized(ctx context.Context, proj *specs.Project, r specs.Resource, b Bind, scope []string, conn *invoke.Connection) error {
	guard := specs.ReadProxy(r).Authorizer
	if guard == "" {
		return nil
	}

	at, name := specs.RefPath(scope, guard)
	out, err := s.reach.workers.Authorize(ctx, worker.CalleeOf(proj, specs.Address{
		Project:     b.Project,
		Environment: b.Environment,
		Scope:       at,
		Kind:        specs.KindFunction,
		Name:        name,
	}), conn)
	if err != nil {
		return fmt.Errorf("proxy: authorizer %s could not be run: %w", guard, err)
	}
	if out.Refused != "" {
		return fmt.Errorf("%w: %s: %s", ErrRefusedByAuthorizer, guard, out.Refused)
	}
	return nil
}
