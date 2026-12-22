package dream

import (
	"fmt"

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
	"github.com/taubyte/tau/services/worker"
	"github.com/taubyte/tau/services/worker/engine"
)

// Handed is what dream hands one node: what every service tau ships says of
// itself, in the order a node starts them, as taud composes a node, and the
// services the node made, those a test reaches held as they were made. A node
// makes only the services it runs.
type Handed struct {
	Manifests  manifestsService.Service
	Database   database.Service
	Primitives primitives.Service
	Worker     *worker.Service
	DNS        *dns.Service
}

var _ service.Shipped = (*Handed)(nil)

// Shipping is what each node of a dream is handed, new for every node.
type Shipping interface {
	Hand() *Handed
}

// Shipped is every service tau ships: what a dream runs unless told otherwise.
type Shipped struct{}

func (Shipped) Hand() *Handed { return &Handed{} }

func (*Handed) Descriptors() []service.Descriptor {
	return []service.Descriptor{
		keyring.Descriptor,
		cm.Descriptor,
		manifests.Descriptor,
		placements.Descriptor,
		vault.Descriptor,
		auth.Descriptor,
		primitives.Descriptor,
		database.Descriptor,
		storage.Descriptor,
		registryclient.Descriptor,
		builderclient.Descriptor,
		engine.Descriptor,
		gatewayclient.Descriptor,
		proxyclient.Descriptor,
		dns.Descriptor,
		plmclient.Descriptor,
		forge.Descriptor,
		control.Descriptor,
	}
}

func (h *Handed) New(name string, on service.Host) (service.Service, error) {
	switch name {
	case service.Keyring:
		return keyring.New(on)
	case service.CM:
		return made(cm.New(on))
	case service.Manifests:
		m, err := manifestsService.New(on)
		h.Manifests = m
		return made(m, err)
	case service.Placement:
		return placement.New(on)
	case service.Vault:
		return vault.New(on)
	case service.Auth:
		return made(auth.New(on))
	case service.Primitives:
		p, err := primitives.New(on)
		h.Primitives = p
		return made(p, err)
	case service.Database:
		d, err := database.New(on)
		h.Database = d
		return made(d, err)
	case service.Storage:
		return made(storage.New(on))
	case service.Registry:
		return registry.New(on)
	case service.Builder:
		return builder.New(on)
	case service.Worker:
		w, err := worker.New(on)
		h.Worker = w
		return made(w, err)
	case service.Gateway:
		return made(gateway.New(on))
	case service.Proxy:
		return made(proxy.New(on))
	case service.DNS:
		d, err := dns.New(on)
		h.DNS = d
		return made(d, err)
	case service.PLM:
		return plm.New(on)
	case service.Forge:
		return forge.New(on)
	case service.Control:
		return control.New(on)
	}
	return nil, fmt.Errorf("%w: %q", service.ErrNotShipped, name)
}

// made is a service a package's New made, or its error with no service beside it.
func made[S service.Service](s S, err error) (service.Service, error) {
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Running is the names a node of shipping runs when its list names none.
func Running(shipping Shipping) []string {
	var out []string
	for _, d := range shipping.Hand().Descriptors() {
		if !d.OnlyNamed {
			out = append(out, d.Name)
		}
	}
	return out
}

// Names is every service shipping hands a node, the ones run only when named too.
func Names(shipping Shipping) []string {
	var out []string
	for _, d := range shipping.Hand().Descriptors() {
		out = append(out, d.Name)
	}
	return out
}
