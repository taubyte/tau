package vault

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/secrets"
	cm "github.com/taubyte/tau/services/cm/client"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// retentionPoll is how often the vault's database rereads the region's retention.
const retentionPoll = time.Minute

var errClosed = errors.New("vault: closed")

// Option configures the vault.
type Option func(*options) error

type options struct {
	secrets []secrets.Option
	limits  protocolcache.Limits
}

// Config is the vault's section: how the keys its secrets are sealed under rotate.
// Unset is pkg/secrets' default.
type Config struct {
	// RotateEvery is how often the vault looks for a key to rotate.
	RotateEvery time.Duration `yaml:"rotateEvery,omitempty"`
	// Grace is how long a key rotated out stays in the keyring, for a writer that
	// read the newest version just before it changed.
	Grace *time.Duration `yaml:"grace,omitempty"`
}

// keys is the section as the vault's keyring client is configured.
func (c Config) keys() []secrets.Option {
	var out []secrets.Option
	if c.RotateEvery != 0 {
		out = append(out, secrets.WithRotationEvery(c.RotateEvery))
	}
	if c.Grace != nil {
		out = append(out, secrets.WithGrace(*c.Grace))
	}
	return out
}

func withBeat(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("a session beats every positive time")
		}
		o.limits.Beat = d
		return nil
	}
}

// New makes the vault on its node, configured by its section.
func New(h service.Host, opts ...Option) (service.Service, error) {
	var cfg Config
	if err := h.Config(&cfg); err != nil {
		return nil, fmt.Errorf("vault: %w", err)
	}
	o := options{limits: protocolcache.DefaultLimits, secrets: cfg.keys()}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, fmt.Errorf("vault: %w", err)
		}
	}
	return &server{h: h, o: o}, nil
}

type server struct {
	h service.Host
	o options

	region  *cm.Settings
	db      kvdb.Instance
	store   *store
	nodes   secrets.Nodes
	secrets *secrets.Secrets
	watches *protocolcache.Server
	server  *rpc.Server

	ctx    context.Context
	cancel context.CancelFunc

	lifecycle sync.Mutex
	closed    bool
}

func (srv *server) Descriptor() service.Descriptor { return Descriptor }

// Start runs the vault on its node: its secrets in a replicated database on the
// peer, following the region's retention, their keys in the keyring.
func (srv *server) Start(ctx context.Context) error {
	h, o := srv.h, srv.o
	srv.ctx, srv.cancel = context.WithCancel(context.Background())
	srv.region = cm.New(h.Peer()).Settings()
	srv.watches = protocolcache.NewServer(o.limits, storeAnswers{})
	db, err := pkgkvdb.Open(h.Peer(), Descriptor.Name,
		pkgkvdb.WithLogger(logging.Logger("tau.vault.db")),
		pkgkvdb.WithObserver(srv.watches),
		pkgkvdb.WithRetentionFrom(cm.Retention{Source: srv.region, Service: Descriptor.Name}, retentionPoll))
	if err != nil {
		srv.Close()
		return fmt.Errorf("vault: opening its database: %w", err)
	}
	srv.db = db
	srv.store = newStore(db)
	srv.nodes = keyring.New(h.Peer())
	if srv.secrets, err = secrets.New(srv.nodes, srv.store, Descriptor.Name, o.secrets...); err != nil {
		srv.Close()
		return err
	}
	if srv.server, err = rpc.Listen(ctx, h.Peer().Host(), Descriptor.Protocol, srv.mount()); err != nil {
		srv.Close()
		return fmt.Errorf("vault: listen on %s: %w", Descriptor.Protocol, err)
	}
	h.Serve(Descriptor.Protocol, srv)
	return nil
}

// Close stops serving and closes what Start opened.
func (srv *server) Close() error {
	srv.lifecycle.Lock()
	if srv.closed {
		srv.lifecycle.Unlock()
		return nil
	}
	srv.closed = true
	srv.lifecycle.Unlock()
	if srv.cancel != nil {
		srv.cancel()
	}
	var errs []error
	if srv.server != nil {
		errs = append(errs, srv.server.Close())
	}
	if srv.secrets != nil {
		errs = append(errs, srv.secrets.Close())
	}
	if srv.nodes != nil {
		errs = append(errs, srv.nodes.Close())
	}
	if srv.db != nil {
		srv.db.Close()
	}
	if srv.region != nil {
		errs = append(errs, srv.region.Close())
	}
	if srv.watches != nil {
		srv.watches.Close()
	}
	return errors.Join(errs...)
}

func (srv *server) closing() error {
	srv.lifecycle.Lock()
	defer srv.lifecycle.Unlock()
	if srv.closed {
		return errClosed
	}
	return nil
}
