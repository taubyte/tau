package dns

import (
	"context"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/dns/zone"
	"github.com/taubyte/tau/services/gateway"
	"github.com/taubyte/tau/services/manifests"
	placements "github.com/taubyte/tau/services/placement"
	statsService "github.com/taubyte/tau/services/stats"
	"github.com/taubyte/tau/services/worker/engine"
)

// Name is what a node's config runs dns under.
const Name = service.DNS

// Descriptor is what it says about itself: stats beside it keeps what it reports.
var Descriptor = service.Descriptor{Name: Name, Needs: []string{service.Stats}}

// Catalog is the names of every service a node of this cloud can run, as the node
// knows them: what `<service>.<zone>` may be asked for.
type Catalog interface {
	ServiceNames() []string
}

// workerBeside is the worker a node runs, as its discovery names it: what it holds and
// its component tier, nil when it runs no components.
type workerBeside interface {
	zone.Projects
	Guests() zone.Guests
	// Placements is the deployments the worker holds, whose zones dns holds.
	Placements() []string
}

var (
	_ Zones     = (*zone.Zones)(nil)
	_ Resolvers = (*zone.Zones)(nil)
)

// hostConfig is what dns reads off its node: its own section and the cloud's zone.
type hostConfig struct {
	Config    `yaml:",inline"`
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
}

// Start answers on the address its section names, from its node: the stats view it
// routes from, manifests' host index, the worker and its component tier for what
// a project's zones say, the cloud's service names, and the DNS-01 values the node
// holds while it proves a certificate.
func (s *Service) Descriptor() service.Descriptor { return Descriptor }

func (s *Service) Start(ctx context.Context, h service.Host) error {
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return err
	}
	router, ok := service.Local[Router](h, statsService.Protocol)
	if !ok {
		return ErrNoRouter
	}
	advice := placements.NewClient(h)
	s.advice = advice
	opts := []option{withRouter(router)}

	views := manifests.ViewsOn(h)
	s.owned = append(s.owned, advice, views)

	// AUTHORED RECORDS NEED A WORKER, because the records are in the compiled project
	// and the worker is what holds one. A dns node without one answers what it can
	// route and nothing an author wrote. Its component tier may be absent, and a zone
	// naming a resolver it cannot run then answers nothing rather than answering that
	// the name is gone.
	beside, hasWorker := service.Local[workerBeside](h, engine.Protocol)
	if hasWorker {
		z, err := zone.New(views, beside, beside.Guests())
		if err != nil {
			return err
		}
		opts = append(opts, withZones(z), withResolvers(z))
	}

	// THE CLOUD'S GENERATED NAMES, when the node knows the cloud's zone, and its own
	// services by name under tau.<cloud> (D108).
	if cfg.CloudFqdn != "" {
		opts = append(opts, withGenerated(Generated{Zone: cfg.CloudFqdn, Hosts: views, Service: gateway.Descriptor.Name}))
	}
	if catalog, ok := service.Get[Catalog](h); ok && h.Cloud() != "" {
		opts = append(opts, withServices(Services{Zone: service.Zone(h.Cloud()), Names: catalog.ServiceNames()}))
	}

	challenges, err := cm.ChallengesOn(ctx, h)
	if err != nil {
		return err
	}
	if challenges != nil {
		s.owned = append(s.owned, challenges)
		opts = append(opts, withChallenges(challenges, cfg.CloudFqdn, service.Zone(h.Cloud())))
	}

	if err := s.assemble(cfg.Config, opts...); err != nil {
		return err
	}
	if err := s.Listen(s.cfg.Listen); err != nil {
		return err
	}
	var worker workerBeside
	if hasWorker {
		worker = beside
	}
	s.reportTo(h, advice, []string{cfg.CloudFqdn, service.Zone(h.Cloud())}, worker)
	return nil
}
