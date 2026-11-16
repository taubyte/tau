package main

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

// shipped is every service this binary runs. This is the one place a node is
// composed (D112): a node makes only the services its file names.
type shipped struct{}

var _ service.Shipped = shipped{}

// Descriptors is IN THE ORDER A NODE STARTS THEM: what a service reaches beside it
// when it starts comes before it.
func (shipped) Descriptors() []service.Descriptor {
	return []service.Descriptor{
		// The keyring first: the cloud's own services seal their keys under it, and
		// keep what a node's genesis.yaml gives them as they start.
		keyring.Descriptor,
		cm.Descriptor,
		manifests.Descriptor,
		// Placement reads the manifests beside its database.
		placement.Descriptor,
		vault.Descriptor,
		auth.Descriptor,
		primitives.Descriptor,
		database.Descriptor,
		storage.Descriptor,
		descriptor.Builder,
		// The worker offers the gateway, the proxy and dns, which start after it,
		// what they need of it.
		engine.Descriptor,
		gateway.Descriptor,
		proxy.Descriptor,
		dns.Descriptor,
		descriptor.PLM,
		forge.Descriptor,
	}
}

func (shipped) New(name string) service.Service {
	switch name {
	case service.Keyring:
		return keyring.New()
	case service.CM:
		return cm.New()
	case service.Manifests:
		return manifests.New()
	case service.Placement:
		return placement.New()
	case service.Vault:
		return vault.New()
	case service.Auth:
		return auth.New()
	case service.Primitives:
		return primitives.New()
	case service.Database:
		return database.New()
	case service.Storage:
		return storage.New()
	case service.Builder:
		return builder.New()
	case service.Worker:
		return worker.New()
	case service.Gateway:
		return gateway.New()
	case service.Proxy:
		return proxy.New()
	case service.DNS:
		return dns.New()
	case service.PLM:
		return plm.New()
	case service.Forge:
		return forge.New()
	}
	return nil
}

// running is the names a node of this binary runs when its file names none.
func running() []string {
	var out []string
	for _, d := range (shipped{}).Descriptors() {
		if !d.OnlyNamed {
			out = append(out, d.Name)
		}
	}
	return out
}
