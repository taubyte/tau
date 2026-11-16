package gateway

import (
	"context"
	"fmt"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/bus"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/storage"
	vaultService "github.com/taubyte/tau/services/vault"
	"github.com/taubyte/tau/services/worker/engine"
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
// projects read through manifests' client, requests placed, transformed, routed and
// admitted on workers on placement's advice, provided certificates and package files
// read through the vault and storage clients, the bus a browser attaches to, and
// where a build's artifact is, which the worker beside it says; generated names are
// ordered through its own cm client.
func (s *Service) Start(ctx context.Context) error {
	h, cfg := s.h, s.section
	workers, err := placement.On(h)
	if err != nil {
		return fmt.Errorf("gateway: a gateway places requests on placement's advice: %w", err)
	}
	views := manifests.ViewsOn(h)
	vault := vaultService.NewClient(h)
	assets := storage.StoreOn(h)
	s.owned = append(s.owned, workers, views, vault, assets)
	p := parts{hosts: views, source: views, workers: workers, admits: workers, secrets: vault, assets: assets}

	// THE NODE'S ONE BUS, which a workload publishes to: a browser attaching here
	// must be on the same mesh.
	if h.Peer().Messaging() != nil {
		buses := bus.On(h.Peer(), h.Cloud())
		s.owned = append(s.owned, buses)
		p.buses = nodeBuses{buses}
	}
	// WHERE A BUILD'S ARTIFACT IS, which the worker beside it answers until the
	// worker serves a package's files (F03). A gateway on a node with no worker
	// serves no package's files.
	if artifacts, ok := service.Local[Artifacts](h, engine.Protocol); ok {
		p.artifacts = artifacts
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
