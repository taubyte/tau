// Package zone answers DNS for the zones a project declares: an adapter between the
// DNS server, the projects it reads and the workers that run a zone's resolver. Both
// arms, the records an author wrote and the resolver function they named, share one
// walk up the labels to the covering zone.
package zone

import (
	"context"
	"fmt"
	"strings"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

// Hosts maps a name somebody owns to the deployment that answers for it.
type Hosts interface {
	ResolveHost(ctx context.Context, fqdn string) (project string, environment string, err error)
}

// Projects reads compiled projects.
type Projects interface {
	At(ctx context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error)
}

// Lookups asks a zone's resolver function about one name, on a worker that runs it.
type Lookups interface {
	Lookup(ctx context.Context, t worker.Target, q invoke.Question) (*invoke.Resolution, error)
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

// covered is the zone that answers for a name, and the deployment it came from.
type covered struct {
	zone        specs.Zone
	project     string
	environment string
}

// covering walks a query name up its labels to the zone that declares it, most
// specific first, stopping at two labels so a miss does not query every public
// suffix. A miss costs one index lookup per label.
func (z *Zones) covering(ctx context.Context, name string) (*covered, error) {
	labels := strings.Split(strings.ToLower(strings.TrimSuffix(name, ".")), ".")

	for i := 0; i+1 < len(labels); i++ {
		apex := strings.Join(labels[i:], ".")

		projectName, environment, err := z.hosts.ResolveHost(ctx, apex)
		if err != nil {
			continue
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
				return &covered{zone: declared, project: projectName, environment: environment}, nil
			}
		}

		// THE INDEX MATCHED AND THE PROJECT DECLARES NO SUCH ZONE. That is a
		// gateway host at this name rather than a zone apex, so the walk
		// carries on: a project may serve `shop.example.com` from a gateway
		// and still declare `example.com` as a zone.
	}
	return nil, nil
}

// Records is the arm an author wrote down.
func (z *Zones) Records(ctx context.Context, name string) (string, []string, error) {
	at, err := z.covering(ctx, name)
	if err != nil || at == nil {
		return "", nil, err
	}
	return at.zone.Fqdn, at.zone.Records, nil
}

// Resolve asks the zone's own function about one name, on a worker over p2p.
//
// NIL WITH NO ERROR IS "NOBODY WAS ASKED": no zone covers the name, or the zone named
// no resolver. Neither is a statement about the name, so the server carries on to
// whatever else it can do.
func (z *Zones) Resolve(ctx context.Context, q invoke.Question) (*invoke.Resolution, error) {
	at, err := z.covering(ctx, q.Name)
	if err != nil || at == nil {
		return nil, err
	}
	if at.zone.Resolver == "" {
		return nil, nil
	}

	// The path arrives from the root (pkg/specs), so the asker is nobody.
	scope, name := specs.RefPath(nil, at.zone.Resolver)
	out, err := z.lookups.Lookup(ctx, worker.Target{
		Project:     at.project,
		Environment: at.environment,
		Scope:       scope,
		Kind:        specs.KindFunction,
		Name:        name,
	}, q)
	if err != nil {
		return nil, fmt.Errorf("zone: asking resolver %q for %s: %w", at.zone.Resolver, at.zone.Fqdn, err)
	}
	return out, nil
}
