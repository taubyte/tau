package dns

import (
	"context"

	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/dns/zone"
	"github.com/taubyte/tau/services/gateway"
	"github.com/taubyte/tau/services/manifests"
	placements "github.com/taubyte/tau/services/placement"
	"github.com/taubyte/tau/services/worker/engine"
	"github.com/taubyte/tau/services/worker/placement"
)

// Name is what a node's config runs dns under.
const Name = service.DNS

// Descriptor is what it says about itself.
var Descriptor = service.Descriptor{Name: Name}

// Catalog is the names of every service a node of this cloud can run, as the node
// knows them: what `<service>.<zone>` may be asked for.
type Catalog interface {
	ServiceProtocols() map[string]protocol.ID
}

// workerBeside is the worker a node runs, as its discovery names it: the projects it
// holds, whose zones dns serves, read until a zone's records are in the registry.
type workerBeside interface {
	zone.Projects
	// Placements is the deployments the worker holds, whose zones dns holds.
	Placements() []string
}

// hostConfig is what dns reads off its node: its own section and the cloud's zone.
type hostConfig struct {
	Config    `yaml:",inline"`
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
}

func (s *Service) Descriptor() service.Descriptor { return Descriptor }

// Start answers on the address its section names, from its node: placement's advice
// for gateways and proxies, manifests' host index, the projects the worker beside it
// holds for what their zones say, a worker over p2p for a zone's resolver, the
// cloud's service names from p2p discovery, and the DNS-01 values the node holds
// while it proves a certificate.
func (s *Service) Start(ctx context.Context) error {
	h, cfg := s.h, s.section
	advice := placements.NewClient(h)
	views := manifests.ViewsOn(h)
	s.owned = append(s.owned, advice, views)
	p := parts{peers: discovered{h}, advice: advice}

	// AUTHORED RECORDS NEED A WORKER BESIDE IT, because the records are in the
	// compiled project the worker holds. A dns node without one answers what it can
	// route and nothing an author wrote. A zone's resolver runs on whichever worker
	// placement advises.
	beside, hasWorker := service.Local[workerBeside](h, engine.Protocol)
	if hasWorker {
		workers, err := placement.On(h)
		if err != nil {
			return err
		}
		s.owned = append(s.owned, workers)
		if p.zones, err = zone.New(views, beside, workers); err != nil {
			return err
		}
	}

	// THE CLOUD'S GENERATED NAMES, when the node knows the cloud's zone, and its own
	// services by name under tau.<cloud> (D108).
	p.generated = generatedIn(cfg.CloudFqdn, views, gateway.Descriptor.Name)
	if catalog, ok := service.Get[Catalog](h); ok && h.Cloud() != "" {
		p.services = servicesIn(service.Zone(h.Cloud()), catalog.ServiceProtocols())
	}

	challenges, err := cm.ChallengesOn(ctx, h)
	if err != nil {
		return err
	}
	if challenges != nil {
		s.owned = append(s.owned, challenges)
		p.challenges = challengesOver(challenges, cfg.CloudFqdn, service.Zone(h.Cloud()))
	}

	if err := s.assemble(cfg.Config, p); err != nil {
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
