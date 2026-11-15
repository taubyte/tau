// Package services is where a name an operator writes in an instance's service list
// meets the service it runs.
package services

import (
	"slices"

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
	"github.com/taubyte/tau/services/plm/hosted"
	"github.com/taubyte/tau/services/primitives"
	"github.com/taubyte/tau/services/proxy"
	statsService "github.com/taubyte/tau/services/stats"
	"github.com/taubyte/tau/services/storage"
	"github.com/taubyte/tau/services/vault"
	workerHosted "github.com/taubyte/tau/services/worker/hosted"
)

// shipped is one service tau ships: its name, its package's New, and the services it
// needs started beside it.
type shipped struct {
	name  string
	new   func() service.Service
	needs []string

	// onlyNamed is a service an instance runs only when its list names it, never as
	// part of the every-service default.
	onlyNamed bool

	// public is a service clients reach over HTTP: it attaches to its node's HTTP
	// (D111), so a node running one serves HTTP.
	public bool
}

// catalog is every service tau ships, IN THE ORDER AN INSTANCE STARTS THEM: what a
// service reaches beside it when it starts comes before it.
func catalog() []shipped {
	return []shipped{
		// The keyring first: the cloud's own services seal their keys under it, and
		// keep what a node's genesis.yaml gives them as they start.
		{name: keyring.Descriptor.Name, new: func() service.Service { return keyring.New() }},
		{name: cm.Name, new: func() service.Service { return cm.New() }},
		{name: statsService.Descriptor.Name, new: func() service.Service { return statsService.New() }},
		{name: manifests.Descriptor.Name, new: func() service.Service { return manifests.New() }},
		// Placement reads the manifests beside its database, and asks stats on its node
		// since when a node it cannot reach has been gone.
		{name: placement.Descriptor.Name, new: func() service.Service { return placement.New() }, needs: []string{statsService.Descriptor.Name}},
		{name: vault.Descriptor.Name, new: func() service.Service { return vault.New() }},
		{name: auth.Descriptor.Name, new: func() service.Service { return auth.New() }, public: true},
		{name: primitives.Descriptor.Name, new: func() service.Service { return primitives.New() }, needs: []string{cm.Name}},
		{name: database.Descriptor.Name, new: func() service.Service { return database.New() }, needs: []string{cm.Name}},
		{name: storage.Descriptor.Name, new: func() service.Service { return storage.New() }, needs: []string{cm.Name}},
		{name: plm.Builder.Name, new: func() service.Service { return builder.New() }},
		// The worker reads its section beside what it reaches through clients, and
		// offers the gateway, the proxy and dns, which start after it, what they need
		// of it.
		{name: workerHosted.Name, new: func() service.Service { return workerHosted.New() }},
		// A gateway and a proxy reach their workloads on placement's advice; stats
		// beside them keeps what they report.
		{name: gateway.Descriptor.Name, new: func() service.Service { return gateway.New() }, needs: []string{statsService.Descriptor.Name}, public: true},
		{name: proxy.Name, new: func() service.Service { return proxy.New() }, needs: []string{statsService.Descriptor.Name}},
		// DNS answers from the stats view, so a node naming it runs stats too.
		{name: dns.Name, new: func() service.Service { return dns.New() }, needs: []string{statsService.Descriptor.Name}},
		// PLM is never part of the default; its queue is a raft group.
		{name: plm.PLM.Name, new: func() service.Service { return hosted.New() }, needs: []string{cm.Name}, onlyNamed: true, public: true},
	}
}

// Public reports whether any of names is a service clients reach over HTTP, so the
// node running them serves HTTP (D111).
func Public(names ...string) bool {
	for _, s := range catalog() {
		if s.public && slices.Contains(names, s.name) {
			return true
		}
	}
	return false
}

// New is the service named, unstarted.
func New(name string) (service.Service, bool) {
	for _, s := range catalog() {
		if s.name == name {
			return s.new(), true
		}
	}
	return nil, false
}

// Needs is what the service named needs started beside it, and what those need, in
// the order an instance starts them.
func Needs(name string) []string {
	want := map[string]bool{}
	var walk func(string)
	walk = func(name string) {
		for _, s := range catalog() {
			if s.name != name {
				continue
			}
			for _, need := range s.needs {
				if !want[need] {
					want[need] = true
					walk(need)
				}
			}
		}
	}
	walk(name)
	var out []string
	for _, s := range catalog() {
		if want[s.name] {
			out = append(out, s.name)
		}
	}
	return out
}

// Default is every service an instance runs when its list names none, in the order
// it starts them.
func Default() []string {
	var out []string
	for _, s := range catalog() {
		if !s.onlyNamed {
			out = append(out, s.name)
		}
	}
	return out
}

// Names is every name New answers, in the order an instance starts them.
func Names() []string {
	all := catalog()
	out := make([]string, 0, len(all))
	for _, s := range all {
		out = append(out, s.name)
	}
	return out
}
