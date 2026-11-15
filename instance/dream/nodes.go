package dream

import (
	"errors"
	"net"
	"slices"
	"sync"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/instance"
	"github.com/taubyte/tau/services/database"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/primitives"
	"github.com/taubyte/tau/services/stats"
	"github.com/taubyte/tau/services/vault"
	"github.com/taubyte/tau/services/worker/engine"
)

// Node is one node of a dream and what dream handed it, which is how a test reaches
// what it composed: the node names none of its services.
type Node struct {
	*instance.Instance
	handed *Handed

	vaultMu sync.Mutex
	vault   *vault.Client
}

// runs is whether n runs the service s, handed or not.
func (n *Node) runs(s service.Service) bool {
	return s != nil && slices.Contains(n.Services(), s.Descriptor().Name)
}

// Manifests is n's manifests, or nil when it runs none.
func (n *Node) Manifests() manifests.Service {
	if n.runs(n.handed.Manifests) {
		return n.handed.Manifests
	}
	return nil
}

// Stats is n's view of the fleet, or nil.
func (n *Node) Stats() stats.Service {
	if n.runs(n.handed.Stats) {
		return n.handed.Stats
	}
	return nil
}

// Database is n's database service, or nil.
func (n *Node) Database() database.Service {
	if n.runs(n.handed.Database) {
		return n.handed.Database
	}
	return nil
}

// Primitives is n's primitives service, or nil.
func (n *Node) Primitives() primitives.Service {
	if n.runs(n.handed.Primitives) {
		return n.handed.Primitives
	}
	return nil
}

// Worker is n's worker once started, or nil.
func (n *Node) Worker() *engine.Service {
	if n.runs(n.handed.Worker) {
		return n.handed.Worker.Worker()
	}
	return nil
}

// Artifacts is where n's worker looks a built resource's artifact up, once started.
func (n *Node) Artifacts() engine.Artifacts {
	if n.runs(n.handed.Worker) {
		return n.handed.Worker.Artifacts()
	}
	return nil
}

// PLMArtifacts is what n's worker reads a built resource's artifact from, plm's
// records on n, once started.
func (n *Node) PLMArtifacts() engine.Artifacts {
	if n.runs(n.handed.Worker) {
		return n.handed.Worker.PLMArtifacts()
	}
	return nil
}

// QueueDepth is what one declared queue holds on n: items waiting and claimed. ok is
// false for an undeclared handle, an unformed group or a node running no worker.
func (n *Node) QueueDepth(handle string) (ready, claimed int, ok bool) {
	if n.runs(n.handed.Worker) {
		return n.handed.Worker.QueueDepth(handle)
	}
	return 0, 0, false
}

// DNSAddrs is where n's dns server bound, or nothing.
func (n *Node) DNSAddrs() []net.Addr {
	if n.runs(n.handed.DNS) {
		return n.handed.DNS.Addrs()
	}
	return nil
}

// Vault is the vault's project secrets as n reads and writes them: one client of
// n's, made on first use and closed with it.
func (n *Node) Vault() *vault.Client {
	n.vaultMu.Lock()
	defer n.vaultMu.Unlock()
	if n.vault == nil {
		n.vault = vault.NewClient(n.HostOf(""))
	}
	return n.vault
}

// Close closes n and what dream made of it.
func (n *Node) Close() error {
	err := n.Instance.Close()
	n.vaultMu.Lock()
	defer n.vaultMu.Unlock()
	if n.vault != nil {
		err = errors.Join(err, n.vault.Close())
	}
	return err
}
