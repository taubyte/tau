package dream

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

// Handed is what dream hands one node: every service, in the order the node starts
// them, and the ones a test reaches, held as they were built.
type Handed struct {
	All []service.Service

	Manifests  manifests.Service
	Stats      stats.Service
	Database   database.Service
	Primitives primitives.Service
	Worker     *worker.Service
	DNS        *dns.Service
}

// Shipping is what each node of a dream is handed, new for every node.
type Shipping interface {
	Hand() *Handed
}

// Shipped is every service tau ships, in the order a node starts them, as taud
// composes a node: what a dream runs unless told otherwise.
type Shipped struct{}

func (Shipped) Hand() *Handed {
	h := &Handed{
		Manifests: manifests.New(), Stats: stats.New(), Database: database.New(),
		Primitives: primitives.New(), Worker: worker.New(), DNS: dns.New(),
	}
	h.All = []service.Service{
		keyring.New(),
		cm.New(),
		h.Stats,
		h.Manifests,
		placement.New(),
		vault.New(),
		auth.New(),
		h.Primitives,
		h.Database,
		storage.New(),
		builder.New(),
		h.Worker,
		gateway.New(),
		proxy.New(),
		h.DNS,
		plm.New(),
	}
	return h
}

// Running is the names a node of shipping runs when its list names none.
func Running(shipping Shipping) []string {
	var out []string
	for _, s := range shipping.Hand().All {
		if !s.Descriptor().OnlyNamed {
			out = append(out, s.Descriptor().Name)
		}
	}
	return out
}

// Names is every service shipping hands a node, the ones run only when named too.
func Names(shipping Shipping) []string {
	var out []string
	for _, s := range shipping.Hand().All {
		out = append(out, s.Descriptor().Name)
	}
	return out
}
