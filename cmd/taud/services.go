package main

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/builder"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/database"
	"github.com/taubyte/tau/services/dns"
	"github.com/taubyte/tau/services/gateway"
	"github.com/taubyte/tau/services/keyring"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/placement"
	"github.com/taubyte/tau/services/plm"
	"github.com/taubyte/tau/services/primitives"
	"github.com/taubyte/tau/services/proxy"
	"github.com/taubyte/tau/services/stats"
	"github.com/taubyte/tau/services/storage"
	"github.com/taubyte/tau/services/vault"
	"github.com/taubyte/tau/services/worker"
)

// shipped is every service this binary runs, new for each node and IN THE ORDER A
// NODE STARTS THEM: what a service reaches beside it when it starts comes before it.
// This is the one place a node is composed (D112).
func shipped() []service.Service {
	return []service.Service{
		// The keyring first: the cloud's own services seal their keys under it, and
		// keep what a node's genesis.yaml gives them as they start.
		keyring.New(),
		cm.New(),
		stats.New(),
		manifests.New(),
		// Placement reads the manifests beside its database.
		placement.New(),
		vault.New(),
		auth.New(),
		primitives.New(),
		database.New(),
		storage.New(),
		builder.New(),
		// The worker offers the gateway, the proxy and dns, which start after it,
		// what they need of it.
		worker.New(),
		gateway.New(),
		proxy.New(),
		dns.New(),
		plm.New(),
	}
}

// running is the names a node of this binary runs when its file names none.
func running() []string {
	var out []string
	for _, s := range shipped() {
		if !s.Descriptor().OnlyNamed {
			out = append(out, s.Descriptor().Name)
		}
	}
	return out
}
