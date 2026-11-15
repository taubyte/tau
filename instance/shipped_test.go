package instance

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

// shipped is what these tests hand a node: every service tau ships, as taud
// composes one, then extra.
func shipped(extra ...service.Service) []service.Service {
	return append([]service.Service{
		keyring.New(), cm.New(), stats.New(), manifests.New(), placement.New(), vault.New(), auth.New(),
		primitives.New(), database.New(), storage.New(), builder.New(), worker.New(), gateway.New(),
		proxy.New(), dns.New(), plm.New(),
	}, extra...)
}

// as is a service a test writes, under the name it is run by.
type as struct {
	service.Service
	name  string
	needs []string
}

func (a as) Descriptor() service.Descriptor {
	return service.Descriptor{Name: a.name, Needs: a.needs}
}
