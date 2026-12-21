package cm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// Service is cm as an instance runs it: where the cloud names its zone, the
// certificate store and the proofs of a project's domains.
type Service interface {
	service.Service

	// Store is the certificate store this node keeps, nil where the cloud names
	// no zone to keep certificates for.
	Store() *Store
}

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

func (s *server) Descriptor() service.Descriptor { return Descriptor }

// Start is cm on an instance: the region's settings, and where the cloud names a
// zone the certificate store, its records in cm's database on the node's raft
// groups and its keys sealed among its own secrets, under keys the keyring holds.
// On the boot its node finds a genesis.yaml, it keeps what the file carries for
// it: a domain key or an ACME account key an operator brings.
func (s *server) Start(ctx context.Context) error {
	if s.listener != nil {
		return errors.New("cm: already started")
	}
	mux := http.NewServeMux()
	cmclient.Serve(mux, s)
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

// heard is cm's database's changes, opened before the store whose sessions it
// tells: no session is bound before there is a store.
type heard struct{ store atomic.Pointer[Store] }

func (h *heard) Changed(key string) {
	if s := h.store.Load(); s != nil {
		s.Changed(key)
	}
}

func (h *heard) Reset() {
	if s := h.store.Load(); s != nil {
		s.Reset()
	}
}

// keep opens the certificate store beside the settings, over cm's database on a
// raft group of cm's nodes, whose every commit its readers' sessions hear.
func (s *server) keep(ctx context.Context, h service.Host, cfg hostConfig, mux *http.ServeMux) error {
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return errors.New("cm: its node opens no raft groups")
	}
	observer := &heard{}
	db, err := raftsql.Open(ctx, raftsql.Config{
		Root: h.Root(), Name: Name, Protocol: Protocol,
		Groups: groups, Host: h.Peer().Host(), Peers: h, Changes: observer,
	})
	if err != nil {
		return fmt.Errorf("cm: %w", err)
	}
	s.also = append(s.also, db)
	challenges, err := ChallengesOn(ctx, h)
	if err != nil {
		return err
	}
	if challenges != nil {
		s.also = append(s.also, challenges)
		challenges.Serve(mux)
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
	db.Mount(mux)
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

func (s *server) Store() *Store { return s.store }

// Settings is the region's: the defaults, and what cm's configuration sets of them.
func (s *server) Settings(context.Context) (cmclient.Region, error) {
	r := cmclient.Defaults()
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
