package ingress

import (
	"context"
	"errors"
	"io"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service"
	authService "github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/cm"
	cmclient "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
	"github.com/taubyte/tau/services/plm/linked"
	storage "github.com/taubyte/tau/services/storage/client"
	vault "github.com/taubyte/tau/services/vault/client"
)

// maxConnections bounds the streams the routes keep to auth.
const maxConnections = 4

// reached is what plm's routes ask the rest of the cloud, each found by discovery:
// auth for a project's links, its roles and who a caller is; the vault for a
// developer's secrets; storage for what a build kept; cm for a domain's claim; and
// manifests for what a deployment runs.
type reached struct {
	projects  Projects
	callers   Callers
	linker    Linker
	vault     Vault
	assets    Assets
	domains   Domains
	published Published
}

// reach builds them from h, and answers what closes with them.
func reach(h service.Host) (reached, []io.Closer, error) {
	self := h.Peer().Host()
	auth, err := plmclient.NewPool(self, plmclient.Discovered(h, plmclient.AuthProtocol), plmclient.AuthProtocol, maxConnections)
	if err != nil {
		return reached{}, nil, err
	}
	also := []io.Closer{closer(auth.Close)}
	identities, err := plmclient.Identities(auth)
	if err != nil {
		return reached{}, also, err
	}
	domains, err := cm.NewDomains(self, cmclient.On(h))
	if err != nil {
		return reached{}, also, err
	}
	links := authService.LinksOn(h)
	secrets := vault.NewClient(h)
	assets := storage.StoreOn(h)
	table := manifests.TableOn(h)
	also = append(also, domains, links, secrets, assets, table)
	projects := linked.Projects{Links: links}
	return reached{
		// THE PROJECT TABLE IS AUTH'S: who a project's owner is and what roles it
		// granted.
		projects: projects,
		linker:   projects,
		// WHO A CALLER IS IS AUTH'S TO SAY, from their tau token.
		callers: identities,
		// PLM NEVER HOLDS A SECRET: it is the process strangers reach. A project's
		// secrets go to the vault over p2p.
		vault:     secrets,
		assets:    assets,
		domains:   claims{domains},
		published: published{table},
	}, also, nil
}

type closer func()

func (c closer) Close() error { c(); return nil }

// published is what a deployment runs, read back for a developer's build against
// it.
type published struct{ manifests.Table }

// Compiled is the object a deployment's pointer names; a NotFound for one never
// published.
func (p published) Compiled(ctx context.Context, project, environment string) ([]byte, error) {
	pointer, err := p.Resolve(ctx, project, environment)
	if errors.Is(err, manifests.ErrNotPublished) {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	if err != nil {
		return nil, err
	}
	return p.Object(ctx, pointer.Object)
}

// claims is the claim route over cm's domain client.
type claims struct{ d *cm.Domains }

func (c claims) Claim(ctx context.Context, project, fqdn string) (DomainClaim, error) {
	claim, err := c.d.Claim(ctx, project, fqdn)
	if errors.Is(err, cm.ErrBadClaim) {
		return DomainClaim{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err != nil {
		return DomainClaim{}, err
	}
	return DomainClaim{Entry: claim.GetEntry(), Type: claim.GetType(), Token: claim.GetToken()}, nil
}
