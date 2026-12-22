package instance

import (
	"context"
	"slices"
	"testing"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/builder"
	builderclient "github.com/taubyte/tau/services/builder/client"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/control"
	"github.com/taubyte/tau/services/database"
	"github.com/taubyte/tau/services/dns"
	"github.com/taubyte/tau/services/forge"
	"github.com/taubyte/tau/services/gateway"
	gatewayclient "github.com/taubyte/tau/services/gateway/client"
	"github.com/taubyte/tau/services/keyring"
	manifestsService "github.com/taubyte/tau/services/manifests"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/placement"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/plm"
	plmclient "github.com/taubyte/tau/services/plm/client"
	"github.com/taubyte/tau/services/primitives"
	"github.com/taubyte/tau/services/proxy"
	proxyclient "github.com/taubyte/tau/services/proxy/client"
	"github.com/taubyte/tau/services/registry"
	registryclient "github.com/taubyte/tau/services/registry/client"
	"github.com/taubyte/tau/services/storage"
	"github.com/taubyte/tau/services/vault"
	vaultclient "github.com/taubyte/tau/services/vault/client"
	"github.com/taubyte/tau/services/worker"
	"github.com/taubyte/tau/services/worker/engine"
)

// has is what these tests ship a node: every service tau ships, as taud's catalog
// makes them, then extra, and the ones a test reaches, held as they were made.
// order is the start order, which a test may change.
type has struct {
	order []service.Descriptor
	extra service.Makers

	manifests  manifestsService.Service
	database   database.Service
	primitives primitives.Service
	worker     *worker.Service
	dns        *dns.Service
	proxy      *proxy.Service
}

var _ service.Shipped = (*has)(nil)

func ships(extra ...service.Maker) *has {
	return &has{
		order: append([]service.Descriptor{
			keyring.Descriptor, cm.Descriptor, manifests.Descriptor, placements.Descriptor, vault.Descriptor,
			auth.Descriptor, primitives.Descriptor, database.Descriptor, storage.Descriptor, registryclient.Descriptor, builderclient.Descriptor,
			engine.Descriptor, gatewayclient.Descriptor, proxyclient.Descriptor, dns.Descriptor, plmclient.Descriptor, forge.Descriptor, control.Descriptor,
		}, service.Makers(extra).Descriptors()...),
		extra: extra,
	}
}

func (h *has) Descriptors() []service.Descriptor { return slices.Clone(h.order) }

func (h *has) New(name string, on service.Host) (service.Service, error) {
	switch name {
	case service.Keyring:
		return keyring.New(on)
	case service.CM:
		return made(cm.New(on))
	case service.Manifests:
		m, err := manifestsService.New(on)
		h.manifests = m
		return made(m, err)
	case service.Placement:
		return placement.New(on)
	case service.Vault:
		return vault.New(on)
	case service.Auth:
		return made(auth.New(on))
	case service.Primitives:
		p, err := primitives.New(on)
		h.primitives = p
		return made(p, err)
	case service.Database:
		d, err := database.New(on)
		h.database = d
		return made(d, err)
	case service.Storage:
		return made(storage.New(on))
	case service.Registry:
		return registry.New(on)
	case service.Builder:
		return builder.New(on)
	case service.Worker:
		w, err := worker.New(on)
		h.worker = w
		return made(w, err)
	case service.Gateway:
		return made(gateway.New(on))
	case service.Proxy:
		p, err := proxy.New(on)
		h.proxy = p
		return made(p, err)
	case service.DNS:
		d, err := dns.New(on)
		h.dns = d
		return made(d, err)
	case service.PLM:
		return plm.New(on)
	case service.Forge:
		return forge.New(on)
	case service.Control:
		return control.New(on)
	}
	return h.extra.New(name, on)
}

func made[S service.Service](s S, err error) (service.Service, error) {
	if err != nil {
		return nil, err
	}
	return s, nil
}

// composed is a node a test made, and what it shipped it.
type composed struct {
	*Instance
	has *has
}

// shipped is what ships ships, for a test that reaches none of it.
func shipped(extra ...service.Maker) *has { return ships(extra...) }

// as is a service a test writes, under the name it is run by: made on a host, it is
// started with it.
type as struct {
	name    string
	Service started
}

func (a as) Descriptor() service.Descriptor { return service.Descriptor{Name: a.name} }

func (a as) New(h Host) (service.Service, error) {
	a.Service.h = h
	return a, nil
}

func (a as) Start(ctx context.Context) error { return a.Service.Start(ctx) }
func (a as) Close() error                    { return a.Service.Close() }

func vaultOf(t testing.TB, n *Instance) *vaultclient.Client {
	v := vaultclient.New(n.Node)
	t.Cleanup(func() { v.Close() })
	return v
}
