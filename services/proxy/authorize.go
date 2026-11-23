package proxy

import (
	"context"
	"errors"
	"fmt"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
)

// The authorizer is asked once per connection, before it is forwarded or routed, so it
// guards both. An authorizer that could not be run refuses the connection: a guard
// that fails open is a guard nothing can count on.

// ErrRefusedByAuthorizer is an authorizer that decided the connection is not carried.
var ErrRefusedByAuthorizer = errors.New("proxy: the authorizer refused the connection")

// authorized says whether this connection may be carried, asking the proxy's
// authorizer when it names one.
func (s *Service) authorized(ctx context.Context, r specs.Resource, b Bind, scope []string, conn *invoke.Connection) error {
	guard := specs.ReadProxy(r).Authorizer
	if guard.Name == "" {
		return nil
	}

	out, err := s.reach.workers.Authorize(ctx, specs.Address{
		Project:     b.Project,
		Environment: b.Environment,
		Scope:       specs.ScopeOf(scope, guard.Namespace),
		Kind:        specs.KindFunction,
		Name:        guard.Name,
	}, conn)
	if err != nil {
		return fmt.Errorf("proxy: authorizer %s could not be run: %w", guard.Name, err)
	}
	if out.Refused != "" {
		return fmt.Errorf("%w: %s: %s", ErrRefusedByAuthorizer, guard.Name, out.Refused)
	}
	return nil
}
