package proxy

import (
	"context"
	"fmt"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/specs"
	pkgstats "github.com/taubyte/tau/pkg/stats"
	"github.com/taubyte/tau/services/manifests"
	statsService "github.com/taubyte/tau/services/stats"
	vaultService "github.com/taubyte/tau/services/vault"
	"github.com/taubyte/tau/services/worker/engine"
	"github.com/taubyte/tau/services/worker/placement"
)

// Name is what a node's config runs the proxy under.
const Name = service.Proxy

// Descriptor is what it says about itself: stats beside it keeps what it reports.
var Descriptor = service.Descriptor{Name: Name, Needs: []string{service.Stats}}

var log = logging.Logger("tau.proxy")

// holder is a worker beside a proxy: the proxies in the projects it has loaded. Which
// proxy resources a proxy listens for still comes from it (F07) until something
// lists a region's proxy resources over the network.
type holder interface {
	Proxies(ctx context.Context) []engine.Proxy
}

// hostConfig is what the proxy reads off its node: its own section and the cloud's zone.
type hostConfig struct {
	Config    `yaml:",inline"`
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
}

// Start serves its proxies the way a gateway serves its routes: their projects read
// from manifests, each connection forwarded to the worker placement advises, a
// terminated certificate a secret read through the secrets client.
func (s *Service) Descriptor() service.Descriptor { return Descriptor }

func (s *Service) Start(ctx context.Context, h service.Host) error {
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return err
	}
	cfg.Config.CloudFqdn = cfg.CloudFqdn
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
	opts := []option{withProjects(projects), withWorkers(workers), withSecrets(vault), withWarn(log.Warnf)}
	if held, ok := service.Local[holder](h, engine.Protocol); ok {
		opts = append(opts, withDeployments(proxies{held}))
	}
	err = s.assemble(cfg.Config, opts...)
	if err != nil {
		return err
	}
	s.reportTo(h)
	sweep, stop := context.WithCancel(context.WithoutCancel(ctx))
	s.stop, s.done = stop, make(chan struct{})
	go func() {
		defer close(s.done)
		s.Run(sweep)
	}()
	return nil
}

// proxies is what the worker beside a proxy holds, as what it binds.
type proxies struct{ held holder }

func (p proxies) Proxies(ctx context.Context) []Bind {
	held := p.held.Proxies(ctx)
	out := make([]Bind, 0, len(held))
	for _, h := range held {
		out = append(out, Bind{Project: h.Project, Environment: h.Environment, Scope: h.Scope, Name: h.Name})
	}
	return out
}

// Report is every socket this node accepts connections on, for dns's SRV answers, and
// the name each answers to: a client resolves the name before it asks for the port.
func (s *Service) Report(snap *statsService.Snapshot) {
	for _, sock := range s.Serving() {
		snap.Serving = append(snap.Serving, sock.Host)
		snap.Sockets = append(snap.Sockets, pkgstats.Socket{
			Host: sock.Host, Protocol: sock.Protocol, Transport: sock.Transport, Port: sock.Port,
		})
	}
}
