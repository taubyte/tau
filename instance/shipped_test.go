package instance

import (
	"testing"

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

// has is what these tests hand a node, every service tau ships as taud composes
// one and then extra, and the ones a test reaches, held as it built them.
type has struct {
	all        []service.Service
	manifests  manifests.Service
	stats      stats.Service
	database   database.Service
	primitives primitives.Service
	worker     *worker.Service
	dns        *dns.Service
	proxy      *proxy.Service
}

func ships(extra ...service.Service) *has {
	h := &has{
		manifests: manifests.New(), stats: stats.New(), database: database.New(),
		primitives: primitives.New(), worker: worker.New(), dns: dns.New(), proxy: proxy.New(),
	}
	h.all = append([]service.Service{
		keyring.New(), cm.New(), h.stats, h.manifests, placement.New(), vault.New(), auth.New(),
		h.primitives, h.database, storage.New(), builder.New(), h.worker, gateway.New(),
		h.proxy, h.dns, plm.New(),
	}, extra...)
	return h
}

// composed is a node a test made, and what it handed it.
type composed struct {
	*Instance
	has *has
}

// shipped is the services ships hands a node, for a test that reaches none.
func shipped(extra ...service.Service) []service.Service { return ships(extra...).all }

// as is a service a test writes, under the name it is run by.
type as struct {
	service.Service
	name  string
	needs []string
}

func (a as) Descriptor() service.Descriptor {
	return service.Descriptor{Name: a.name, Needs: a.needs}
}

func vaultOf(t testing.TB, n *Instance) *vault.Client {
	v := vault.NewClient(n.HostOf(""))
	t.Cleanup(func() { v.Close() })
	return v
}
