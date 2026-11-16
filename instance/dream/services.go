package dream

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/builder"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/database"
	"github.com/taubyte/tau/services/dns"
	"github.com/taubyte/tau/services/forge"
	"github.com/taubyte/tau/services/gateway"
	"github.com/taubyte/tau/services/keyring"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/placement"
	"github.com/taubyte/tau/services/plm"
	"github.com/taubyte/tau/services/plm/descriptor"
	"github.com/taubyte/tau/services/primitives"
	"github.com/taubyte/tau/services/proxy"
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
	Manifests  manifests.Service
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
		placement.Descriptor,
		vault.Descriptor,
		auth.Descriptor,
		primitives.Descriptor,
		database.Descriptor,
		storage.Descriptor,
		descriptor.Builder,
		engine.Descriptor,
		gateway.Descriptor,
		proxy.Descriptor,
		dns.Descriptor,
		descriptor.PLM,
		forge.Descriptor,
	}
}

func (h *Handed) New(name string) service.Service {
	switch name {
	case service.Keyring:
		return keyring.New()
	case service.CM:
		return cm.New()
	case service.Manifests:
		h.Manifests = manifests.New()
		return h.Manifests
	case service.Placement:
		return placement.New()
	case service.Vault:
		return vault.New()
	case service.Auth:
		return auth.New()
	case service.Primitives:
		h.Primitives = primitives.New()
		return h.Primitives
	case service.Database:
		h.Database = database.New()
		return h.Database
	case service.Storage:
		return storage.New()
	case service.Builder:
		return builder.New()
	case service.Worker:
		h.Worker = worker.New()
		return h.Worker
	case service.Gateway:
		return gateway.New()
	case service.Proxy:
		return proxy.New()
	case service.DNS:
		h.DNS = dns.New()
		return h.DNS
	case service.PLM:
		return plm.New()
	case service.Forge:
		return forge.New()
	}
	return nil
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
