package cm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/genesis"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/secrets"
	"github.com/taubyte/tau/pkg/secrets/kvstore"
	"github.com/taubyte/tau/services/cm/settings"
	statsService "github.com/taubyte/tau/services/stats"
)

// Service is cm as an instance runs it: where the cloud names its zone, the
// certificate store and the proofs of a project's domains.
type Service interface {
	service.Service

	// Store is the certificate store this node keeps, nil where the cloud names
	// no zone to keep certificates for.
	Store() *Store
}

// ChallengeDatabase is where DNS-01 answers live while an order is proved; a node
// running cm holds it, so the answers replicate through a node that is always up.
const ChallengeDatabase = "cm-challenges"

// hostConfig is what cm reads off its instance: the cloud's zone and the cloud-wide
// `cm:` keys.
type hostConfig struct {
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
	CM        Config `yaml:"cm,omitempty"`
}

// New is cm, unstarted. Start builds it from its instance.
func New() Service { return &server{} }

type server struct {
	store    *Store
	secrets  *secrets.Secrets
	listener *rpc.Server
	also     []io.Closer
}

// Start is cm on an instance: the region's settings, and where the cloud names a
// zone the certificate store, its records in the databases the instance shares and
// its keys sealed among its own secrets, under keys the keyring holds. On the boot
// its node finds a genesis.yaml, it keeps what the file carries for it: a domain key
// or an ACME account key an operator brings.
func (s *server) Start(ctx context.Context, h service.Host) error {
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return err
	}
	if cfg.CloudFqdn == "" && cfg.CM.Certificate.ACME.Enabled {
		// A cloud that issues certificates issues them for its zone.
		return fmt.Errorf("%w, and this node names none (cloudfqdn)", ErrNoZone)
	}

	mux := http.NewServeMux()
	settings.Serve(mux, s)
	if cfg.CloudFqdn != "" {
		if err := s.keep(ctx, h, cfg, mux); err != nil {
			return err
		}
	}
	listener, err := rpc.Listen(ctx, h.Peer().Host(), Protocol, mux)
	if err != nil {
		return err
	}
	s.listener = listener
	h.Serve(Protocol, s)
	return nil
}

// keep opens the certificate store beside the settings.
func (s *server) keep(ctx context.Context, h service.Host, cfg hostConfig, mux *http.ServeMux) error {
	db, err := s.database(h, Name)
	if err != nil {
		return err
	}
	if _, err := s.database(h, ChallengeDatabase); err != nil {
		return err
	}
	kept, err := s.database(h, SecretsDatabase)
	if err != nil {
		return err
	}
	sealed, err := secrets.New(secrets.OnHost(h), kvstore.New(kept, kvstore.SystemClock{}), Name, secrets.WithGenesisFallback())
	if err != nil {
		return err
	}
	s.secrets = sealed
	s.also = append(s.also, closer(sealed.Close))
	if err := takeGenesis(ctx, h, sealed); err != nil {
		return err
	}
	challenges, err := ChallengesOn(ctx, h)
	if err != nil {
		return err
	}
	if challenges != nil {
		s.also = append(s.also, challenges)
	}
	whole := cfg.CM
	whole.Certificate.Zone = cfg.CloudFqdn
	whole.Certificate.Services = ServicesZone(h.Cloud())
	resolver, err := whole.resolver()
	if err != nil {
		return err
	}
	store, err := Open(h.Peer().Host(), db, whole, sealed, challenges, WithClock(h.Now), WithResolver(resolver), WithStoreLogger(storeLog.Warnf))
	if err != nil {
		return err
	}
	store.handle(mux)
	s.store = store
	return nil
}

// takeGenesis keeps what genesis.yaml carries for cm, on the boot that finds one: a
// domain key or an ACME account key, each as a version of its key; anything else as
// a secret by its name. It waits by the node's retry for a keyring to seal under.
func takeGenesis(ctx context.Context, h service.Host, sealed *secrets.Secrets) error {
	f, ok := service.Get[*genesis.File](h)
	if !ok {
		return nil
	}
	for name, value := range f.For(Name) {
		kept := name
		if name == DomainSecret || name == AccountSecret {
			kept = fmt.Sprintf("%s/%020d-genesis", name, h.Now().UnixNano())
		}
		if err := h.Retry().Do(ctx, func() error { return sealed.Set(ctx, cloudKey, kept, []byte(value)) }); err != nil {
			return fmt.Errorf("cm: keeping %s from genesis.yaml: %w", name, err)
		}
	}
	return nil
}

// Report says how many of cm's secrets are sealed under the genesis ring.
func (s *server) Report(snap *statsService.Snapshot) {
	if s.secrets != nil {
		snap.Transient(Name, s.secrets.Transient())
	}
}

// database is the database called name, the instance's own when it shares them,
// else one opened here and closed with cm.
func (s *server) database(h service.Host, name string) (kvdb.Instance, error) {
	if dbs, ok := service.Get[service.Databases](h); ok {
		return dbs.Database(name)
	}
	db, err := pkgkvdb.Open(h.Peer(), name)
	if err != nil {
		return nil, err
	}
	s.also = append(s.also, closer(func() error { db.Close(); return nil }))
	return db, nil
}

func (s *server) Store() *Store { return s.store }

// Settings is the region's: the defaults, until a cloud can set them.
func (s *server) Settings(context.Context) (settings.Region, error) { return settings.Defaults(), nil }

// Locator is where a caller finds cm: the nodes running it, and the store beside
// the caller, nil where none is.
type Locator interface {
	Members() []libp2ppeer.ID
	Store() *Store
}

// On is cm as the instance h finds it, asked at call time: the nodes its finder
// names, and the store the cm beside it keeps.
func On(h service.Host) Locator { return located{h} }

type located struct{ h service.Host }

func (l located) Members() []libp2ppeer.ID { return service.Serving(l.h, Protocol) }

func (l located) Store() *Store {
	if local, ok := service.Local[Service](l.h, Protocol); ok {
		return local.Store()
	}
	return nil
}

// Close stops the listener and the store, then what Start opened.
func (s *server) Close() error {
	var errs []error
	if s.listener != nil {
		errs = append(errs, s.listener.Close())
	}
	if s.store != nil {
		errs = append(errs, s.store.Close())
	}
	for i := len(s.also) - 1; i >= 0; i-- {
		errs = append(errs, s.also[i].Close())
	}
	s.also = nil
	return errors.Join(errs...)
}

type closer func() error

func (c closer) Close() error { return c() }
