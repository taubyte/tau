package gateway

import (
	"context"
	"fmt"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/bus"
	cm "github.com/taubyte/tau/services/cm/client"
	gatewayclient "github.com/taubyte/tau/services/gateway/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

// hostConfig is what the gateway reads off its node: its own section and the
// cloud's zone.
type hostConfig struct {
	Config    `yaml:",inline"`
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
}

func (s *Service) Descriptor() service.Descriptor { return gatewayclient.Descriptor }

// Start builds the gateway's parts from its node and serves: names resolved and
// projects read through manifests' client, requests placed, transformed, routed,
// admitted and served a package's files on the workers placement names, asked through
// the gateway's own placement client, and the bus a browser attaches to; certificates
// are ordered through its own cm client.
func (s *Service) Start(ctx context.Context) error {
	h, cfg := s.h, s.section
	workers, err := worker.New(h.Peer())
	if err != nil {
		return fmt.Errorf("gateway: a gateway places requests on placement's advice: %w", err)
	}
	advice := placements.New(h.Peer())
	views := manifests.New(h.Peer()).Views(h.Region())
	s.owned = append(s.owned, workers, views)
	on := placedWorkers{placement: advice, workers: workers}
	p := parts{hosts: views, source: views, workers: on, admits: on}

	// THE NODE'S ONE BUS, which a workload publishes to: a browser attaching here
	// must be on the same mesh.
	if h.Peer().Messaging() != nil {
		buses := bus.On(h.Peer(), h.Cloud())
		s.owned = append(s.owned, buses)
		p.buses = nodeBuses{buses}
	}
	var at cm.HostConfig
	if err := h.Config(&at); err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	certs, err := cm.New(h.Peer()).Issued(at, h.Cloud())
	if err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	if certs != nil {
		s.owned = append(s.owned, certs)
		p.issuer = certs
	}
	if err := s.assemble(cfg.Config, p); err != nil {
		return err
	}
	var held Held
	if certs != nil {
		held = certs
	}
	s.reportTo(h, advice, held)
	return nil
}

// nodeBuses is the node's bus as a gateway attaches a browser to it.
type nodeBuses struct{ *bus.Handle }

func (b nodeBuses) Attach(ctx context.Context, handle string) (Attachment, error) {
	a, err := b.Handle.Attach(ctx, handle)
	if err != nil {
		return nil, err
	}
	return a, nil
}
