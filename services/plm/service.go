package plm

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/forge/drivers"
	"github.com/taubyte/tau/pkg/tenancy"
	authService "github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/auth/projects"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/plm/clients"
	"github.com/taubyte/tau/services/plm/descriptor"
	"github.com/taubyte/tau/services/plm/ingress"
	"github.com/taubyte/tau/services/plm/ingress/forgeauth"
	"github.com/taubyte/tau/services/plm/jobs"
	"github.com/taubyte/tau/services/plm/linked"
	"github.com/taubyte/tau/services/storage"
	"github.com/taubyte/tau/services/vault"
)

// maxConnections bounds the streams plm keeps to auth and to the other build
// nodes. It is small because every answer is cached in front of it (the hook
// secrets) and everything else is once per job.
const maxConnections = 4

// Service is the plm service as an instance runs it: the queue and the job
// records, and the routes in front of them, attached to the node's HTTP at
// plm.tau.<cloud> (D111).
type Service interface {
	jobs.Service
	service.Public
}

// config is the plm service's section, and the cloud-wide keys it reads.
type config struct {
	ingress.Config `yaml:",inline"`

	CloudFqdn string          `yaml:"cloudfqdn,omitempty"`
	Tenancy   []string        `yaml:"tenancy,omitempty"`
	Forges    []drivers.Forge `yaml:"forges,omitempty"`
	CM        cm.Config       `yaml:"cm,omitempty"`
}

// server is the plm service: the queue and the job records (control), the routes
// in front of them (ingress, which Start built), and what Start opened for them, closed
// with them.
type server struct {
	*ingress.Service
	control jobs.Service
	also    []io.Closer

	// named is the certificate its routes answer plm.tau.<cloud> with.
	named *cm.Named
}

var _ Service = (*server)(nil)

type closer func()

func (c closer) Close() error { c(); return nil }

// Start builds the service from its instance: the queue a raft group the
// instance opens and the job records a database on the peer (the control,
// services/plm/jobs), then the routes in front of them, asking that control
// in-process and the other plm nodes over p2p when it does not lead; auth
// reached by discovery, the projects in auth's table, the link credentials in the
// vault, logs and artifacts in storage, domain claims and its certificate from cm.
func (f *server) Descriptor() service.Descriptor { return descriptor.PLM }

func (f *server) Start(ctx context.Context, h service.Host) error {
	if f.control != nil {
		return errors.New("build: already started")
	}
	var cfg config
	if err := h.Config(&cfg); err != nil {
		return err
	}
	f.control = jobs.New()
	if err := f.control.Start(ctx, h); err != nil {
		return err
	}
	options, err := f.wire(ctx, h, cfg)
	if err != nil {
		return err
	}
	if f.named, err = cm.NamedOn(h); err != nil {
		return fmt.Errorf("plm: %w", err)
	}
	f.also = append(f.also, f.named)
	svc, err := ingress.New(cfg.Config, options...)
	if err != nil {
		return err
	}
	f.Service = svc
	return svc.Start(ctx)
}

func (f *server) wire(ctx context.Context, h service.Host, cfg config) ([]ingress.Option, error) {
	self := h.Peer().Host()
	auth, err := clients.NewPool(self, clients.Discovered(h, clients.AuthProtocol), clients.AuthProtocol, maxConnections)
	if err != nil {
		return nil, err
	}
	f.also = append(f.also, closer(auth.Close))
	others, err := clients.NewPool(self, clients.Others(h, descriptor.Protocol), descriptor.Protocol, maxConnections)
	if err != nil {
		return nil, err
	}
	f.also = append(f.also, closer(others.Close))
	elsewhere, err := clients.Builds(others)
	if err != nil {
		return nil, err
	}
	builds := routed{here: f.control.Local(), elsewhere: elsewhere, queue: f.control}
	identities, err := clients.Identities(auth)
	if err != nil {
		return nil, err
	}

	served, err := tenancy.Parse(cfg.Tenancy)
	if err != nil {
		return nil, err
	}
	registry, err := drivers.Registry(cfg.Forges)
	if err != nil {
		return nil, err
	}
	forges, err := forgeauth.New(registry)
	if err != nil {
		return nil, err
	}

	table := manifests.TableOn(h)
	// A link's credentials are auth's; a developer's secrets are the vault's.
	credentials := authService.LinkCredentialsOn(h)
	projectSecrets := vault.NewClient(h)
	assets := storage.StoreOn(h)
	linkedTo := projects.On(h)
	f.also = append(f.also, table, credentials, projectSecrets, assets, linkedTo)
	links := linked.Projects{Table: linkedTo}

	domains, err := cm.NewDomains(self, cm.On(h))
	if err != nil {
		return nil, err
	}
	f.also = append(f.also, domains)

	options := []ingress.Option{
		ingress.WithLogger(logging.Logger("tau.plm").Infof),
		// THE PROJECT TABLE IS AUTH'S: who a project's owner is and what roles it
		// granted. This role writes it only through the link and grant routes,
		// after authorizing the caller.
		ingress.WithLinker(links),
		ingress.WithProjects(links),
		// WHO A CALLER IS IS AUTH'S TO SAY, from their tau token.
		ingress.WithCallers(identities),
		ingress.WithJobs(builds),
		ingress.WithDeliveries(forges),
		ingress.WithTenancy(served),
		ingress.WithCloudFqdn(cfg.CloudFqdn),
		ingress.WithAssets(assets),
		ingress.WithPublished(published{table.Now}),
		// PLM never holds a secret: it is the process strangers reach. A project's
		// secrets go to the vault over p2p; a link's hook secret is read from auth.
		ingress.WithVault(projectSecrets),
		ingress.WithHooks(hooks{linked.Credentials{Projects: links, Links: credentials}}),
		ingress.WithDomains(claims{domains}),
	}
	// A forge with no signed webhook reports pushes on its own feed (Gerrit's
	// stream-events), subscribed to as a second source (ingress/streams.go).
	if len(registry.EventHosts()) > 0 {
		options = append(options, ingress.WithStreams(forges, links))
	}
	return options, nil
}

// Close stops the routes, then the control, then what Start opened for them.
func (f *server) Close() error {
	var errs []error
	if f.Service != nil {
		errs = append(errs, f.Service.Close())
	}
	if f.control != nil {
		errs = append(errs, f.control.Close())
	}
	for i := len(f.also) - 1; i >= 0; i-- {
		errs = append(errs, f.also[i].Close())
	}
	f.also = nil
	return errors.Join(errs...)
}

// Built, WaitForLeader and Local are the control's: the plm service is what a
// worker asks what a deployment runs.
func (f *server) Built(project, environment, resource string) (string, error) {
	if f.control == nil {
		return "", jobs.ErrNotStarted
	}
	return f.control.Built(project, environment, resource)
}

func (f *server) WaitForLeader(ctx context.Context) error {
	if f.control == nil {
		return jobs.ErrNotStarted
	}
	return f.control.WaitForLeader(ctx)
}

func (f *server) Local() jobs.Local { return f.control.Local() }

// Certificate is what a handshake for plm.tau.<cloud> is answered with.
func (f *server) Certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return f.named.Certificate(hello)
}

// Public is plm's routes, which the node's HTTP serves at plm.tau.<cloud>; nil
// before Start.
func (f *server) Public() http.Handler {
	if f.Service == nil {
		return nil
	}
	return f.Service.Handler()
}

// published is what a deployment runs, read back for a developer's build against
// it, resolved per call since which manifests answers is a routing question.
type published struct {
	table func(context.Context) (manifests.Table, error)
}

func (p published) Environments(ctx context.Context, project string) ([]string, error) {
	t, err := p.table(ctx)
	if err != nil {
		return nil, err
	}
	return t.Environments(ctx, project)
}

// Compiled is the object a deployment's pointer names.
func (p published) Compiled(ctx context.Context, project, environment string) ([]byte, error) {
	t, err := p.table(ctx)
	if err != nil {
		return nil, err
	}
	pointer, err := t.Resolve(ctx, project, environment)
	if err != nil {
		return nil, err
	}
	return t.Object(ctx, pointer.Object)
}

// hooks is a project's webhook as a delivery is checked against it: its
// repositories, from manifests, each with its own secret, from auth.
type hooks struct{ linked.Credentials }

// Hook is ErrNoHook for a project none of whose repositories has a secret set: one
// that can be pushed to was linked AND had a secret set for the repository pushed.
func (l hooks) Hook(ctx context.Context, project string) (ingress.Hook, error) {
	repositories, err := l.Projects.Repositories(ctx, project)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return ingress.Hook{}, fmt.Errorf("%w: %w", ingress.ErrNoHook, err)
	}
	if err != nil {
		return ingress.Hook{}, err
	}
	hook := ingress.Hook{Project: project}
	for _, repository := range repositories {
		rec, found, err := l.Of(ctx, project, repository)
		if err != nil {
			return ingress.Hook{}, err
		}
		if !found || len(rec.GetHookSecret()) == 0 {
			continue
		}
		repo := ingress.HookRepository{Key: repository, Secret: rec.GetHookSecret()}
		if len(rec.GetPreviousHookSecret()) > 0 {
			repo.Previous, repo.Replaced = rec.GetPreviousHookSecret(), time.Unix(0, rec.GetReplacedAt())
		}
		hook.Repositories = append(hook.Repositories, repo)
	}
	if len(hook.Repositories) == 0 {
		return ingress.Hook{}, fmt.Errorf("%w: project %s has no hook secret set", ingress.ErrNoHook, project)
	}
	return hook, nil
}

// claims is the claim route over cm's domain client.
type claims struct{ d *cm.Domains }

func (c claims) Claim(ctx context.Context, project, fqdn string) (ingress.DomainClaim, error) {
	claim, err := c.d.Claim(ctx, project, fqdn)
	if errors.Is(err, cm.ErrBadClaim) {
		return ingress.DomainClaim{}, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err != nil {
		return ingress.DomainClaim{}, err
	}
	return ingress.DomainClaim{Entry: claim.GetEntry(), Type: claim.GetType(), Token: claim.GetToken()}, nil
}
