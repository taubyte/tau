package dns

import (
	"context"

	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/dns/zone"
	gatewayclient "github.com/taubyte/tau/services/gateway/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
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

// hostConfig is what dns reads off its node: its own section and the cloud's zone.
type hostConfig struct {
	Config    `yaml:",inline"`
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
}

func (s *Service) Descriptor() service.Descriptor { return Descriptor }

// Start answers on the address its section names, from its node: placement's advice
// for gateways and proxies, manifests' host index and the compiled projects whose
// zones it serves, a worker over p2p for a zone's resolver, the cloud's service names
// from p2p discovery, and the DNS-01 values the node holds while it proves a
// certificate.
func (s *Service) Start(ctx context.Context) error {
	h, cfg := s.h, s.section
	advice := placements.New(h.Peer())
	views := manifests.New(h.Peer()).Views(h.Region())
	s.owned = append(s.owned, advice, views)
	p := parts{peers: discovered{h}, advice: advice}

	// A PROJECT'S ZONE IS SERVED HERE, read from its compiled project through
	// manifests while the zone is still in the config, and from its asset in the
	// registry once it is there. A worker is asked only for a zone's resolver, on
	// whichever one placement advises.
	projects, err := manifests.NewCache(views, specs.Load)
	if err != nil {
		return err
	}
	workers, err := worker.New(h.Peer())
	if err != nil {
		return err
	}
	s.owned = append(s.owned, workers)
	if p.zones, err = zone.New(views, projects, workers); err != nil {
		return err
	}

	// THE CLOUD'S GENERATED NAMES, when the node knows the cloud's zone, and its own
	// services by name under tau.<cloud> (D108).
	p.generated = generatedIn(cfg.CloudFqdn, h.Region(), views, gatewayclient.Descriptor.Name)
	if catalog, ok := service.Get[Catalog](h); ok && h.Cloud() != "" {
		p.services = servicesIn(service.Zone(h.Cloud()), catalog.ServiceProtocols())
	}

	var at cm.HostConfig
	if err := h.Config(&at); err != nil {
		return err
	}
	challenges, err := cm.New(h.Peer()).Challenges(ctx, at, h)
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
	s.reportTo(h, advice, []string{cfg.CloudFqdn, service.Zone(h.Cloud())}, region{assigned: views, projects: projects})
	return nil
}
