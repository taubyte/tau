package gateway

import (
	"context"
	"fmt"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/bus"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/manifests"
	vaultService "github.com/taubyte/tau/services/vault"
	"github.com/taubyte/tau/services/worker/placement"
)

// hostConfig is what the gateway reads off its node: its own section and the
// cloud's zone.
type hostConfig struct {
	Config    `yaml:",inline"`
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
}

func (s *Service) Descriptor() service.Descriptor { return Descriptor }

// Start builds the gateway's parts from its node and serves: names resolved and
// projects read through manifests' client, requests placed, transformed, routed,
// admitted and served a package's files on workers on placement's advice, provided
// certificates read through the vault's client, and the bus a browser attaches to;
// generated names are ordered through its own cm client.
func (s *Service) Start(ctx context.Context) error {
	h, cfg := s.h, s.section
	workers, err := placement.On(h)
	if err != nil {
		return fmt.Errorf("gateway: a gateway places requests on placement's advice: %w", err)
	}
	views := manifests.ViewsOn(h)
	vault := vaultService.NewClient(h)
	s.owned = append(s.owned, workers, views, vault)
	p := parts{hosts: views, source: views, workers: workers, admits: workers, secrets: vault}

	// THE NODE'S ONE BUS, which a workload publishes to: a browser attaching here
	// must be on the same mesh.
	if h.Peer().Messaging() != nil {
		buses := bus.On(h.Peer(), h.Cloud())
		s.owned = append(s.owned, buses)
		p.buses = nodeBuses{buses}
	}
	certs, err := cm.ClientOn(h)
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
	s.reportTo(h, held)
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
