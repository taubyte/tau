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
	"github.com/taubyte/tau/services/cm/settings"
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

// New makes cm on its node, refusing a cloud that issues certificates and names no
// zone to issue them for, or a resolver that is not one.
func New(h service.Host) (Service, error) {
	cfg, err := hostConfigOn(h)
	if err != nil {
		return nil, err
	}
	if cfg.CloudFqdn == "" && cfg.CM.Certificate.ACME.Enabled {
		// A cloud that issues certificates issues them for its zone.
		return nil, fmt.Errorf("%w, and this node names none (cloudfqdn)", ErrNoZone)
	}
	if _, err := cfg.CM.resolver(); err != nil {
		return nil, err
	}
	return &server{h: h, cfg: cfg}, nil
}

type server struct {
	h        service.Host
	cfg      hostConfig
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

func (s *server) Start(ctx context.Context) error {
	if s.listener != nil {
		return errors.New("cm: already started")
	}
	mux := http.NewServeMux()
	settings.Serve(mux, s)
	if s.cfg.CloudFqdn != "" {
		if err := s.keep(ctx, s.h, s.cfg, mux); err != nil {
			return err
		}
	}
	listener, err := rpc.Listen(ctx, s.h.Peer().Host(), Protocol, mux)
	if err != nil {
		return err
	}
	s.listener = listener
	s.h.Serve(Protocol, s)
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
// keep opens the certificate store beside the settings, over a database of cm's own
// whose every commit, here or merged from another cm node, its readers' sessions
// hear.
func (s *server) keep(ctx context.Context, h service.Host, cfg hostConfig, mux *http.ServeMux) error {
	observer := &heard{}
	db, err := pkgkvdb.Open(h.Peer(), Name,
		pkgkvdb.WithLogger(storeLog),
		pkgkvdb.WithObserver(observer),
		pkgkvdb.WithRetentionFrom(s.retention(), retentionPoll))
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
	store, err := Open(h, db, whole, challenges, WithClock(h.Now), WithStoreLogger(storeLog.Warnf))
	if err != nil {
		return err
	}
	s.store = store
	observer.store.Store(store)
	if f, ok := service.Get[*genesis.File](h); ok {
		store.keepGenesis(f, h.Retry())
	}
	store.handle(mux)
	return nil
}

// keepGenesis keeps what genesis.yaml carries for cm, on the boot that finds one: a
// domain key or an ACME account key, each as a version of its key; anything else as
// a secret by its name. It seals them under whichever keyring discovery finds, for as
// long as the store is open, and the store reads or mints none of its keys before.
func (s *Store) keepGenesis(f *genesis.File, retry rpc.Retry) {
	part, held := f.Hold(Name)
	kept := make(chan struct{})
	s.genesis = kept
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for name, value := range part {
			as := name
			if name == DomainSecret || name == AccountSecret {
				as = fmt.Sprintf("%s/%020d-genesis", name, s.now().UnixNano())
			}
			for {
				err := retry.Do(s.ctx, func() error { return s.secrets.Set(s.ctx, cloudKey, as, []byte(value)) })
				if err == nil {
					break
				}
				if s.ctx.Err() != nil {
					return
				}
				s.logf("cm: keeping %s from genesis.yaml: %v", name, err)
			}
		}
		close(kept)
		held.Kept()
	}()
}

// settled waits until what genesis.yaml carries for cm is kept: the cloud's keys are
// the operator's when genesis brings them, never one minted before they are kept.
func (s *Store) settled(ctx context.Context) error {
	if s.genesis == nil {
		return nil
	}
	select {
	case <-s.genesis:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// database is the database called name, the instance's own when it shares them,
// else one opened here and closed with cm.
func (s *server) database(h service.Host, name string) (kvdb.Instance, error) {
	if dbs, ok := service.Get[service.Databases](h); ok {
		return dbs.Database(name, s.retention())
	}
	db, err := pkgkvdb.Open(h.Peer(), name, pkgkvdb.WithRetentionFrom(s.retention(), retentionPoll))
	if err != nil {
		return nil, err
	}
	s.also = append(s.also, closer(func() error { db.Close(); return nil }))
	return db, nil
}

func (s *server) Store() *Store { return s.store }

// retention is the T cm's databases keep, read from cm's own settings.
func (s *server) retention() settings.Retention { return settings.Retention{Source: s, Service: Name} }

// Settings is the region's: the defaults, and what cm's configuration sets of them.
func (s *server) Settings(context.Context) (settings.Region, error) {
	r := settings.Defaults()
	if s.cfg.CM.Revisions > 0 {
		r.Revisions = s.cfg.CM.Revisions
	}
	return r, nil
}

// Locator is where a caller finds cm: the nodes running it, the caller's own first
// when it runs cm.
type Locator interface {
	Peers() []libp2ppeer.ID
}

// On is cm as the instance h finds it, asked at call time: the nodes its finder
// names.
func On(h service.Host) Locator { return located{h} }

type located struct{ h service.Host }

func (l located) Peers() []libp2ppeer.ID { return l.h.Find(Protocol).Known() }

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
