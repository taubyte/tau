package proxy

import (
	"context"
	"fmt"
	"sort"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/manifests"
	vaultService "github.com/taubyte/tau/services/vault"
	"github.com/taubyte/tau/services/worker/placement"
)

// Name is what a node's config runs the proxy under.
const Name = service.Proxy

// Descriptor is what it says about itself.
var Descriptor = service.Descriptor{Name: Name}

var log = logging.Logger("tau.proxy")

// hostConfig is what the proxy reads off its node: its own section and the cloud's zone.
type hostConfig struct {
	Config    `yaml:",inline"`
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
}

func (s *Service) Descriptor() service.Descriptor { return Descriptor }

// Start serves its proxies the way a gateway serves its routes: their projects read
// from manifests, each connection forwarded to the worker placement advises, a
// terminated certificate a secret read through the secrets client.
func (s *Service) Start(ctx context.Context) error {
	h, cfg := s.h, s.section
	workers, err := placement.On(h)
	if err != nil {
		return fmt.Errorf("proxy: a proxy reaches a workload through placement: %w", err)
	}
	views := manifests.ViewsOn(h)
	vault := vaultService.NewClient(h)
	s.owned = append(s.owned, workers, views, vault)
	projects, err := manifests.NewCache(views, specs.Load)
	if err != nil {
		return err
	}
	s.assemble(cfg.Config, parts{projects: projects, workers: workers, secrets: vault, deployments: region{assigned: views, projects: projects}})
	s.reportTo(h)
	sweep, stop := context.WithCancel(context.WithoutCancel(ctx))
	s.stop, s.done = stop, make(chan struct{})
	go func() {
		defer close(s.done)
		s.Run(sweep)
	}()
	return nil
}

// Assignments is every deployment placed in this proxy's region (manifests.Views).
type Assignments interface {
	Assigned(ctx context.Context) ([]manifests.Assignment, error)
}

// region is every proxy resource the deployments placed in this proxy's region
// declare, read from their compiled projects.
type region struct {
	assigned Assignments
	projects Projects
}

// Proxies fails when the region's deployments cannot be listed.
func (r region) Proxies(ctx context.Context) (Held, error) {
	assigned, err := r.assigned.Assigned(ctx)
	if err != nil {
		return Held{}, err
	}
	var out []Bind
	unread := map[manifests.Deployment]bool{}
	for _, d := range assigned {
		at := manifests.Deployment{Project: d.Project, Environment: d.Environment}
		proj, _, err := r.projects.At(ctx, at)
		if err != nil {
			unread[at] = true
			continue
		}
		eachScope(proj, nil, func(scope []string) {
			names, err := proj.Names(scope, specs.KindProxy)
			if err != nil {
				return
			}
			for _, name := range names {
				out = append(out, Bind{Project: d.Project, Environment: d.Environment, Scope: append([]string(nil), scope...), Name: name})
			}
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return Held{Binds: out, Unread: unread}, nil
}

// eachScope visits scope and every namespace under it.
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
