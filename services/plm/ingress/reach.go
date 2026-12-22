package ingress

import (
	"io"

	"github.com/taubyte/tau/core/service"
	auth "github.com/taubyte/tau/services/auth/client"
	"github.com/taubyte/tau/services/plm/linked"
	storage "github.com/taubyte/tau/services/storage/client"
)

// reached is what plm's routes ask the rest of the cloud, each found by discovery:
// auth for a project's links, its roles and who a caller is; and storage for the
// logs a build kept.
type reached struct {
	projects Projects
	callers  Callers
	linker   Linker
	assets   Assets
}

// reach builds them from h, and answers what closes with them.
func reach(h service.Host) (reached, []io.Closer) {
	authority := auth.New(h.Peer())
	identities := authority.Identities()
	links := authority.Links()
	assets := storage.New(h.Peer())
	also := []io.Closer{identities, links, assets}
	projects := linked.Projects{Links: links}
	return reached{
		// THE PROJECT TABLE IS AUTH'S: who a project's owner is and what roles it
		// granted.
		projects: projects,
		linker:   projects,
		// WHO A CALLER IS IS AUTH'S TO SAY, from their tau token.
		callers: identities,
		assets:  assets,
	}, also
}
