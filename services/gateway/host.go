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

// Start builds the gateway from its node: names resolved and projects read through
// manifests' client, requests placed on workers on placement's advice, provided
// certificates and package files read through the secrets and storage clients, and
// what the node offers beside it: the bus a browser attaches to and who may attach,
// and where a build's artifact is; generated names are ordered through its own cm
// client.
func (s *Service) Descriptor() service.Descriptor { return Descriptor }

func (s *Service) Start(ctx context.Context, h service.Host) error {
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return err
	}
	cfg.Config.CloudFqdn = cfg.CloudFqdn
	workers, err := placement.On(h)
	if err != nil {
		return fmt.Errorf("gateway: a gateway places requests on placement's advice: %w", err)
	}
	views := manifests.ViewsOn(h)
	vault := vaultService.NewClient(h)
	assets := storage.StoreOn(h)
	s.owned = append(s.owned, workers, views, vault, assets)

	opts := []option{
		withHosts(views), withSource(views), withWorkers(workers),
		withSecrets(vault), withClock(h.Now),
	}
	// THE NODE'S ONE BUS, which a workload publishes to: a browser attaching here
	// must be on the same mesh.
	if h.Peer().Messaging() != nil {
		buses := bus.On(h.Peer(), h.Cloud())
		s.owned = append(s.owned, buses)
		opts = append(opts, withBuses(nodeBuses{buses}))
	}
	// WHAT THE WORKER BESIDE IT ANSWERS: who may attach to one instance of a bus, and
	// where a build's artifact is. A gateway on a node with no worker admits nothing
	// and serves no package's files.
	if admits, ok := service.Local[Admits](h, engine.Protocol); ok {
		opts = append(opts, withAdmission(admits))
	}
	if artifacts, ok := service.Local[Artifacts](h, engine.Protocol); ok {
		opts = append(opts, withFiles(artifacts, assets))
	}
	certs, err := cm.ClientOn(h)
	if err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	if certs != nil {
		s.owned = append(s.owned, certs)
		opts = append(opts, withIssuer(certs))
	}
	if cfg.TLS {
		opts = append(opts, withTLS())
	}
	if err := s.assemble(cfg.Config, opts...); err != nil {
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
