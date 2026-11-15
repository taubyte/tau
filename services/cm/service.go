package cm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/genesis"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/secrets"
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

// hostConfig is what cm, and a service using it, reads off its instance: the
// cloud's zone and the cloud-wide `cm:` keys.
type hostConfig struct {
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
	CM        Config `yaml:"cm,omitempty"`
}

// New is cm, unstarted. Start builds it from its instance.
func New() Service { return &server{} }

type server struct {
	store    *Store
	listener *rpc.Server
	also     []io.Closer
}

// Start is cm on an instance: the region's settings, and where the cloud names a
// zone the certificate store, its records in the databases the instance shares and
// its keys sealed among its own secrets, under keys the keyring holds. On the boot
// its node finds a genesis.yaml, it keeps what the file carries for it: a domain key
// or an ACME account key an operator brings.
func (s *server) Descriptor() service.Descriptor { return Descriptor }

func (s *server) Start(ctx context.Context, h service.Host) error {
	cfg, err := hostConfigOn(h)
	if err != nil {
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

// retentionPoll is how often cm's database rereads the region's retention.
const retentionPoll = time.Minute

// heard is cm's database's observer, opened before the store whose sessions it
// tells: no session is bound before there is a store.
type heard struct{ store atomic.Pointer[Store] }

func (h *heard) Put(key string, value []byte) {
	if s := h.store.Load(); s != nil {
		s.Put(key, value)
	}
}

func (h *heard) Delete(key string) {
	if s := h.store.Load(); s != nil {
		s.Delete(key)
	}
}

// retention is T as cm's own settings give it, for its database.
func (s *server) retention(ctx context.Context) (time.Duration, error) {
	r, err := s.Settings(ctx)
	return r.Retention, err
}

// keep opens the certificate store beside the settings, over a database of cm's own
// whose every commit, here or merged from another cm node, its readers' sessions
// hear.
func (s *server) keep(ctx context.Context, h service.Host, cfg hostConfig, mux *http.ServeMux) error {
	observer := &heard{}
	db, err := pkgkvdb.Open(h.Peer(), Name,
		pkgkvdb.WithLogger(storeLog),
		pkgkvdb.WithObserver(observer),
		pkgkvdb.WithRetentionFrom(s.retention, retentionPoll))
	if err != nil {
		return err
	}
	s.also = append(s.also, closer(func() error { db.Close(); return nil }))
	if _, err := s.database(h, ChallengeDatabase); err != nil {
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
	whole.Certificate.Services = service.Zone(h.Cloud())
	resolver, err := whole.resolver()
	if err != nil {
		return err
	}
	store, err := Open(h, db, whole, challenges, WithClock(h.Now), WithResolver(resolver), WithStoreLogger(storeLog.Warnf))
	if err != nil {
		return err
	}
	s.store = store
	observer.store.Store(store)
	if err := takeGenesis(ctx, h, store.secrets); err != nil {
		return err
	}
	store.handle(mux)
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
	if s.store != nil {
		snap.Transient(Name, s.store.secrets.Transient())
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
