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

// hostConfig is what the proxy reads off its node: its own section and the cloud's zone.
type hostConfig struct {
	Config    `yaml:",inline"`
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
}

func (s *Service) Descriptor() service.Descriptor { return proxyclient.Descriptor }

// Start serves its proxies the way a gateway serves its routes: those placement has
// it carry, their projects read from manifests, each connection forwarded to the
// worker placement advises.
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
	srvs := cm.New(h.Peer()).Srv()
	s.owned = append(s.owned, srvs)
	s.assemble(cfg.Config, parts{projects: projects, workers: workers, listeners: carried{advice}, srvs: srvs})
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
