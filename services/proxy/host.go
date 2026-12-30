package proxy

import (
	"context"
	"fmt"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	proxyclient "github.com/taubyte/tau/services/proxy/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

var log = logging.Logger("tau.proxy")

// hostConfig is what the proxy reads off its node: its own section, the cloud's zone,
// and how the cloud issues certificates.
type hostConfig struct {
	Config    `yaml:",inline"`
	CloudFqdn string    `yaml:"cloudfqdn,omitempty"`
	CM        cm.Config `yaml:"cm,omitempty"`
}

func (s *Service) Descriptor() service.Descriptor { return proxyclient.Descriptor }

// Start serves its proxies the way a gateway serves its routes: those placement has
// it carry, their projects read from manifests, each connection forwarded to the
// workers placement names, asked through the proxy's own placement client.
func (s *Service) Start(ctx context.Context) error {
	h, cfg := s.h, s.section
	workers, err := worker.New(h.Peer())
	if err != nil {
		return fmt.Errorf("proxy: a proxy reaches a workload through placement: %w", err)
	}
	views := manifests.New(h.Peer()).Views(h.Region())
	s.owned = append(s.owned, workers, views)
	projects, err := manifests.NewCache(views, specs.Load)
	if err != nil {
		return err
	}
	advice := placements.New(h.Peer())
	views.Tell(s.told)
	advice.Tell(s.told)
	certs := cm.New(h.Peer())
	srvs := certs.Srv()
	s.owned = append(s.owned, srvs)
	p := parts{projects: projects, workers: placedWorkers{placement: advice, workers: workers}, listeners: carried{advice}, srvs: srvs}
	held, err := certs.Issued(cm.HostConfig{CloudFqdn: cfg.CloudFqdn, CM: cfg.CM}, h.Cloud())
	if err != nil {
		return fmt.Errorf("proxy: %w", err)
	}
	if held != nil {
		s.owned = append(s.owned, held)
		p.certs = held
	}
	s.assemble(cfg.Config, p)
	s.reportTo(h, advice)
	s.owned = append(s.owned, advice)
	sweep, stop := context.WithCancel(context.WithoutCancel(ctx))
	s.stop, s.done = stop, make(chan struct{})
	go func() {
		defer close(s.done)
		s.Run(sweep)
	}()
	return nil
}

// carried is what placement has this proxy carry, as what it binds.
type carried struct{ placement *placements.Client }

func (c carried) Listeners(ctx context.Context) ([]Bind, error) {
	ls, err := c.placement.Listeners(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Bind, 0, len(ls))
	for _, l := range ls {
		out = append(out, Bind{Project: l.Project, Environment: l.Environment, Scope: l.Scope, Name: l.Name})
	}
	return out, nil
}
