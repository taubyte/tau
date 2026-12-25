// Package zone answers DNS for the zones a project declares: an adapter between the
// DNS server, the projects it reads and the workers that run a zone's resolver. A
// name is walked up its labels once, to the zone that covers it, and everything the
// server answers about the name comes off that one zone.
package zone

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

// Hosts maps a name somebody owns to the deployment that answers for it.
// manifests.ErrNoHost is the answer "nobody"; any other error is an index that could
// not be asked.
type Hosts interface {
	ResolveHost(ctx context.Context, fqdn string) (project string, environment string, err error)
}

// Projects reads compiled projects.
type Projects interface {
	At(ctx context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error)
}

// Lookups asks a zone's resolver function about one name, on a worker that runs it.
type Lookups interface {
	Lookup(ctx context.Context, at worker.Callee, q invoke.Question) (*invoke.Resolution, error)
}

// Zones is the adapter. Construct it with New.
type Zones struct {
	hosts    Hosts
	projects Projects
	lookups  Lookups
}

// New wires the adapter: without any of the three there is no zone to find or no
// resolver to ask.
func New(hosts Hosts, projects Projects, lookups Lookups) (*Zones, error) {
	if hosts == nil {
		return nil, fmt.Errorf("zone: no host index, so no name can be mapped to a project")
	}
	if projects == nil {
		return nil, fmt.Errorf("zone: no projects, so no zone can be read")
	}
	if lookups == nil {
		return nil, fmt.Errorf("zone: no worker to ask, so no resolver can be")
	}
	return &Zones{hosts: hosts, projects: projects, lookups: lookups}, nil
}

// Covered is the hosted zone a name is in, and the deployment that declares it.
type Covered struct {
	// Zone is the zone: its apex, the records its author wrote and its resolver.
	Zone specs.Zone

	project     string
	environment string
	declared    *specs.Project
}

// Injected is the resources the deployment answers on name with: the names a hosted
// zone points at a gateway or a proxy. Never a generated name, nor one another
// provider answers for.
func (c *Covered) Injected(name string) []specs.Host {
	var out []specs.Host
	for _, h := range c.declared.At(strings.TrimSuffix(name, ".")) {
		if !h.Generated && !h.External {
			out = append(out, h)
		}
	}
	return out
}

// Below reports whether the deployment answers on a name under name, which makes
// name a node of the zone even when nothing is written at it.
func (c *Covered) Below(name string) bool {
	suffix := "." + strings.ToLower(strings.TrimSuffix(name, "."))
	for _, h := range c.declared.Hosts() {
		if !h.Generated && !h.External && len(h.Fqdn) > len(suffix) && strings.EqualFold(h.Fqdn[len(h.Fqdn)-len(suffix):], suffix) {
			return true
		}
	}
	return false
}

// Covering walks name up its labels to the hosted zone that declares it, most
// specific first, stopping at two labels so a miss does not query every public
// suffix. A miss costs one index lookup per label. Nil, with no error, when no zone
// covers the name.
//
// AN INDEX OR A PROJECT THAT CANNOT BE READ IS AN ERROR, never a miss: it says
// nothing about whether a zone covers the name.
func (z *Zones) Covering(ctx context.Context, name string) (*Covered, error) {
	labels := strings.Split(strings.ToLower(strings.TrimSuffix(name, ".")), ".")

	for i := 0; i+1 < len(labels); i++ {
		apex := strings.Join(labels[i:], ".")

		projectName, environment, err := z.hosts.ResolveHost(ctx, apex)
		if errors.Is(err, manifests.ErrNoHost) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("zone: asking who answers on %s: %w", apex, err)
		}

		proj, _, err := z.projects.At(ctx, manifests.Deployment{Project: projectName, Environment: environment})
		if err != nil {
			// The index says this project owns the apex and its compiled form
			// is not readable here. The next label up is not the answer — this
			// one is, and it is unavailable — so the walk stops.
			return nil, fmt.Errorf("zone: reading %s/%s for %s: %w", projectName, environment, apex, err)
		}

		for _, declared := range proj.Zones() {
			if declared.Fqdn == apex {
				return &Covered{Zone: declared, project: projectName, environment: environment, declared: proj}, nil
			}
		}

		// THE INDEX MATCHED AND THE PROJECT DECLARES NO SUCH ZONE. That is a
		// name a resource answers on rather than a zone apex, so the walk
		// carries on: a project may answer on `shop.example.com` and declare
		// `example.com` as its zone.
	}
	return nil, nil
}

// Resolve asks c's own function about one name, on a worker over p2p.
//
// NIL WITH NO ERROR IS "NOBODY WAS ASKED": the zone named no resolver, which is no
// statement about the name.
func (z *Zones) Resolve(ctx context.Context, c *Covered, q invoke.Question) (*invoke.Resolution, error) {
	if c.Zone.Resolver == "" {
		return nil, nil
	}

	// The path arrives from the root (pkg/specs), so the asker is nobody.
	scope, name := specs.RefPath(nil, c.Zone.Resolver)
	out, err := z.lookups.Lookup(ctx, worker.CalleeOf(c.declared, worker.Target{
		Project:     c.project,
		Environment: c.environment,
		Scope:       scope,
		Kind:        specs.KindFunction,
		Name:        name,
	}), q)
	if err != nil {
		return nil, fmt.Errorf("zone: asking resolver %q for %s: %w", c.Zone.Resolver, c.Zone.Fqdn, err)
	}
	return out, nil
}
