package engine

import (
	"context"
	"errors"
	"sort"

	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

// The one traversal for what this node can fire and drain. Manifests does not
// enumerate, so it covers only deployments already served. A scope is not only a
// namespace: a workflow holds the queues and drivers it lowered to.

// eachDeployment calls visit once per (project, environment) this node holds. A held
// pointer whose object cannot be read is skipped; the next pass retries.
func (s *Service) eachDeployment(ctx context.Context, visit func(proj *specs.Project, name, environment string)) {
	for _, at := range s.projects.Keys() {
		proj, _, err := s.projects.At(ctx, at)
		if err != nil {
			continue
		}
		visit(proj, at.Project, at.Environment)
	}
}

// eachScope calls visit for the given scope and then every scope within it,
// including those a lowered kind produced.
func eachScope(proj *specs.Project, scope []string, visit func(scope []string)) {
	visit(scope)

	scopes, err := proj.Scopes(scope)
	if err != nil {
		return
	}
	for _, namespace := range scopes {
		eachScope(proj, append(append([]string{}, scope...), namespace), visit)
	}
}

// ImageBuilds is the build of every image a deployment this node holds runs: each
// package of the container tier's type built from its source, as the registry is
// asked for its artifact. An image named by its reference and a builtin are no
// build. A held deployment that cannot be read is an error, so nothing is decided
// from part of the answer.
func (s *Service) ImageBuilds(ctx context.Context) ([]registry.Identity, error) {
	var out []registry.Identity
	for _, at := range s.projects.Keys() {
		proj, pointer, err := s.projects.At(ctx, at)
		if err != nil {
			return nil, err
		}
		var failed error
		eachScope(proj, nil, func(scope []string) {
			names, err := proj.Names(scope, specs.KindPackage)
			if err != nil {
				failed = errors.Join(failed, err)
				return
			}
			for _, name := range names {
				r, id, err := proj.Resource(scope, specs.KindPackage, name)
				if err != nil {
					failed = errors.Join(failed, err)
					continue
				}
				pkg := specs.ReadPackage(r)
				if pkg.Type != specs.PackageTypeOci || pkg.Source.Kind == specs.PackageSourceKindImage || pkg.Source.Kind == specs.PackageSourceKindBuiltin {
					continue
				}
				out = append(out, ArtifactOf(at, pointer, id))
			}
		})
		if failed != nil {
			return nil, failed
		}
	}
	return out, nil
}

// At is the compiled project for one deployment, from this node's cache.
func (s *Service) At(ctx context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error) {
	return s.projects.At(ctx, at)
}

// Scaled is one service in a deployment this node holds, with the scale its author
// set, whether nothing that keeps state is attached to it, and the handle placement
// knows it by.
type Scaled struct {
	Target    Target
	Handle    string
	Min       int
	Stateless bool
}

// Services is every service in the deployments this node holds, sorted by handle.
func (s *Service) Services(ctx context.Context) []Scaled {
	var out []Scaled
	s.eachDeployment(ctx, func(proj *specs.Project, name, environment string) {
		eachScope(proj, nil, func(scope []string) {
			names, err := proj.Names(scope, specs.KindService)
			if err != nil {
				return
			}
			for _, service := range names {
				r, id, err := proj.Resource(scope, specs.KindService, service)
				if err != nil {
					continue
				}
				out = append(out, Scaled{
					Target:    Target{Project: name, Environment: environment, Scope: append([]string(nil), scope...), Kind: specs.KindService, Name: service},
					Handle:    specs.Handle(name, environment, id),
					Min:       int(specs.ReadServiceScale(r).Min),
					Stateless: !r.Stateful(),
				})
			}
		})
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Handle < out[j].Handle })
	return out
}
