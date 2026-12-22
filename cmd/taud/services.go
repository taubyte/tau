package main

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

func (shipped) New(name string, h service.Host) (service.Service, error) {
	switch name {
	case service.Keyring:
		return keyring.New(h)
	case service.CM:
		return made(cm.New(h))
	case service.Manifests:
		return made(manifestsService.New(h))
	case service.Placement:
		return placement.New(h)
	case service.Vault:
		return vault.New(h)
	case service.Auth:
		return made(auth.New(h))
	case service.Primitives:
		return made(primitives.New(h))
	case service.Database:
		return made(database.New(h))
	case service.Storage:
		return made(storage.New(h))
	case service.Registry:
		return registry.New(h)
	case service.Builder:
		return builder.New(h)
	case service.Worker:
		return made(worker.New(h))
	case service.Gateway:
		return made(gateway.New(h))
	case service.Proxy:
		return made(proxy.New(h))
	case service.DNS:
		return made(dns.New(h))
	case service.PLM:
		return plm.New(h)
	case service.Forge:
		return forge.New(h)
	case service.Control:
		return control.New(h)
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
