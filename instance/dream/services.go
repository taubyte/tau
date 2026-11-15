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

// Shipping is the services each node of a dream is handed, new for every node.
type Shipping interface {
	Services() []service.Service
}

// Shipped is every service tau ships, in the order a node starts them, as taud
// composes a node: what a dream runs unless told otherwise.
type Shipped struct{}

func (Shipped) Services() []service.Service {
	return []service.Service{
		keyring.New(),
		cm.New(),
		stats.New(),
		manifests.New(),
		placement.New(),
		vault.New(),
		auth.New(),
		primitives.New(),
		database.New(),
		storage.New(),
		builder.New(),
		worker.New(),
		gateway.New(),
		proxy.New(),
		dns.New(),
		plm.New(),
	}
}

// Running is the names a node of shipping runs when its list names none.
func Running(shipping Shipping) []string {
	var out []string
	for _, s := range shipping.Services() {
		if !s.Descriptor().OnlyNamed {
			out = append(out, s.Descriptor().Name)
		}
	}
	return out
}

// Names is every service shipping hands a node, the ones run only when named too.
func Names(shipping Shipping) []string {
	var out []string
	for _, s := range shipping.Services() {
		out = append(out, s.Descriptor().Name)
	}
	return out
}
