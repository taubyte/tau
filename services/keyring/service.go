package keyring

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
	"github.com/taubyte/tau/pkg/raft"
)

const (
	defaultMaxVersions = 4
	defaultMinInterval = time.Minute
	defaultRingEvery   = 24 * time.Hour
	defaultReconcile   = time.Minute
	defaultSettle      = 2 * time.Second

	// defaultLifetime is how long a stored copy is kept, used or not. A client
	// rotates a key in use once a quarter of its lifetime is left: days of passes
	// to move its secrets before the keyring deletes the copy.
	defaultLifetime = 30 * 24 * time.Hour
	// defaultLease is how long a released copy waits for a use before it goes:
	// longer than a client's rotation interval (an hour) and how long it keeps a key
	// hot (ten minutes), so a secret a release missed, in any node's store, is
	// opened or moved, which is a use, before its copy goes.
	defaultLease = 24 * time.Hour

	// rosterPoll is how often the roster is read for a change worth a pass.
	rosterPoll = time.Second

	// callTimeout bounds one call to another peer.
	callTimeout = 10 * time.Second
)

// Config is the operator's configuration of a node's keyring.
type Config struct {
	// Key seals this node's shares on disk. It never leaves the node. Empty
	// derives one from the node's identity, which sits beside the shares.
	Key string `yaml:"key"`
	// Lifetime is how long a stored copy of a key is kept before the keyring
	// deletes it; Lease how long a copy its client released is kept for a use
	// before the keyring deletes it, shorter than Lifetime. Zero is each one's
	// default. Whichever node leads applies its own, so every keyring node of a
	// cloud carries the same.
	Lifetime time.Duration `yaml:"lifetime,omitempty"`
	Lease    time.Duration `yaml:"lease,omitempty"`
}

// options is the section as options, before those New is given.
func (c Config) options() []Option {
	var out []Option
	if c.Lifetime != 0 {
		out = append(out, WithKeyLifetime(c.Lifetime))
	}
	if c.Lease != 0 {
		out = append(out, WithReleaseLease(c.Lease))
	}
	return out
}

var (
	ErrNoRoot      = errors.New("keyring: no directory to keep this node's shares in")
	ErrNoConsensus = errors.New("keyring: no raft groups to keep rings and keys in")
	errClosed      = errors.New("keyring: closed")
)

// Option configures the keyring.
type Option func(*options) error

type options struct {
	maxVersions int
	minInterval time.Duration
	ringEvery   time.Duration
	reconcile   time.Duration
	settle      time.Duration
	round       time.Duration
	lifetime    time.Duration
	lease       time.Duration
	clock       Clock
}

// WithKeyLifetime is how long a stored copy of a key is kept, from when it is
// stored, before the keyring deletes it, used or not.
func WithKeyLifetime(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("a key's lifetime must be positive")
		}
		o.lifetime = d
		return nil
	}
}

// WithReleaseLease is how long a copy its client released waits for a use before
// the keyring deletes it. It must be shorter than the lifetime, and should be
// longer than a client's rotation interval and how long it keeps a key hot.
func WithReleaseLease(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("a lease must be positive")
		}
		o.lease = d
		return nil
	}
}

// WithMaxVersions is how many versions of a stored key are kept before the keyring
// releases the oldest, each to go once a lease passes with no use. At least two: the
// version a client's secrets are moving to, and the one they are moving from.
func WithMaxVersions(n int) Option {
	return func(o *options) error {
		if n < 2 {
			return errors.New("a key keeps at least two versions")
		}
		o.maxVersions = n
		return nil
	}
}

// WithMinInterval is the least time between two versions of a stored key. A store
// inside it keeps nothing and answers with the newest version.
func WithMinInterval(d time.Duration) Option {
	return func(o *options) error {
		if d < 0 {
			return errors.New("a minimum interval cannot be negative")
		}
		o.minInterval = d
		return nil
	}
}

// WithRingEvery is how old the newest ring may get before the leader makes the
// next one over the same roster. Zero leaves it to roster changes.
func WithRingEvery(d time.Duration) Option {
	return func(o *options) error {
		if d < 0 {
			return errors.New("a ring interval cannot be negative")
		}
		o.ringEvery = d
		return nil
	}
}

// WithReconcileEvery is how often a node runs its upkeep: the leader makes a ring
// that is due and retires what is unused, every node repairs its shares.
func WithReconcileEvery(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("a reconcile interval must be positive")
		}
		o.reconcile = d
		return nil
	}
}

// withRoundTimeout is how long a round may take before the leader gives up on it.
func withRoundTimeout(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("a round timeout must be positive")
		}
		o.round = d
		return nil
	}
}

func withSettle(d time.Duration) Option {
	return func(o *options) error {
		o.settle = d
		return nil
	}
}

func withClock(c Clock) Option {
	return func(o *options) error {
		o.clock = c
		return nil
	}
}

// New makes the keyring on its node, refusing a node with no directory for its
// shares or a key it cannot keep them under.
func New(h service.Host, opts ...Option) (service.Service, error) {
	var cfg Config
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	if h.Root() == "" {
		return nil, ErrNoRoot
	}
	o, err := resolve(append(cfg.options(), opts...))
	if err != nil {
		return nil, err
	}
	atRest, err := newAtRest(h.Peer().Host(), cfg.Key)
	if err != nil {
		return nil, err
	}
	return &server{instance: h, o: o, atRest: atRest}, nil
}

type server struct {
	o      options
	atRest *atRest

	host     host.Host
	instance service.Host
	storage  Storage
	local    Local
	clock    Clock
	genesis  *heldGenesis

	maxVersions int
	minInterval time.Duration
	ringEvery   time.Duration
	reconcileEv time.Duration
	settle      time.Duration
	lifetime    time.Duration
	lease       time.Duration

	roundTimeout time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	nudge  chan struct{}

	lifecycle sync.Mutex
	started   bool
	closed    bool
	server    *rpc.Server

	mu         sync.Mutex
	rounds     map[string]*round
	lastRoster []string
	// leaseLed is whether this node has swept since a pass last found it not
	// leading; leaseRoster and leaseRing the roster and the newest ring's peers then,
	// and leaseFrom when the leases last restarted.
	leaseLed    bool
	leaseRoster []string
	leaseRing   []string
	leaseFrom   int64

	// writing serialises the leader's versioned writes.
	writing sync.Mutex

	conns peers
	owned []io.Closer
}

func (srv *server) Descriptor() service.Descriptor { return Descriptor }

// Start runs the keyring on its node: its rings and stored keys in the raft group
// its node opens, its shares under the node's directory, its roster the nodes
// discovery finds serving it. On the boot its node finds a genesis.yaml, it keeps
// the genesis key the file carries.
func (srv *server) Start(ctx context.Context) error {
	h, o := srv.instance, srv.o
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return ErrNoConsensus
	}
	logger.Info(srv.atRest.posture())
	local, err := openShares(filepath.Join(h.Root(), Descriptor.Name), srv.atRest, o.clock)
	if err != nil {
		return err
	}
	cluster, err := groups.Group(Namespace)
	if err != nil {
		local.Close()
		return fmt.Errorf("keyring: opening its raft group: %w", err)
	}
	srv.assemble(h, raftStorage{cluster}, local, o)
	if err := srv.takeGenesis(ctx, h); err != nil {
		srv.Close()
		return err
	}
	if err := srv.serve(ctx); err != nil {
		return err
	}
	h.Serve(Protocol, srv)
	return nil
}

// resolve is the options applied over the defaults.
func resolve(opts []Option) (options, error) {
	o := options{
		maxVersions: defaultMaxVersions,
		minInterval: defaultMinInterval,
		ringEvery:   defaultRingEvery,
		reconcile:   defaultReconcile,
		settle:      defaultSettle,
		round:       defaultRoundTimeout,
		lifetime:    defaultLifetime,
		lease:       defaultLease,
		clock:       systemClock{},
	}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return o, fmt.Errorf("keyring: %w", err)
		}
	}
	if o.lease >= o.lifetime {
		return o, fmt.Errorf("keyring: a lease of %s is not shorter than a key's lifetime of %s", o.lease, o.lifetime)
	}
	return o, nil
}

// assemble builds the keyring over its storage and local shares. It starts nothing.
func (srv *server) assemble(h service.Host, storage Storage, local Local, o options) {
	ctx, cancel := context.WithCancel(context.Background())
	srv.host, srv.instance, srv.storage, srv.local, srv.clock = h.Peer().Host(), h, storage, local, o.clock
	srv.maxVersions, srv.minInterval, srv.ringEvery, srv.reconcileEv, srv.settle = o.maxVersions, o.minInterval, o.ringEvery, o.reconcile, o.settle
	srv.roundTimeout, srv.lifetime, srv.lease = o.round, o.lifetime, o.lease
	srv.ctx, srv.cancel = ctx, cancel
	srv.nudge = make(chan struct{}, 1)
	srv.rounds = map[string]*round{}
	srv.conns = peers{host: srv.host, open: map[peer.ID]*rpc.Client{}}
	srv.owned = []io.Closer{storage, local}
}

// serve listens and starts the upkeep: a pass every reconcile interval, and one
// whenever the roster changes.
func (srv *server) serve(ctx context.Context) error {
	srv.lifecycle.Lock()
	defer srv.lifecycle.Unlock()
	switch {
	case srv.closed:
		return errClosed
	case srv.started:
		return errors.New("keyring: already started")
	}
	server, err := rpc.Listen(ctx, srv.host, Protocol, srv.mount())
	if err != nil {
		return fmt.Errorf("keyring: listen on %s: %w", Protocol, err)
	}
	srv.server, srv.started = server, true
	srv.wg.Add(2)
	go func() {
		defer srv.wg.Done()
		srv.reconcileLoop()
	}()
	go func() {
		defer srv.wg.Done()
		srv.watchRoster()
	}()
	return nil
}

// Close stops serving, waits for background work, and closes the storage and the
// share store.
func (srv *server) Close() error {
	if srv.cancel == nil {
		return nil
	}
	srv.cancel()
	srv.lifecycle.Lock()
	if srv.closed {
		srv.lifecycle.Unlock()
		return nil
	}
	srv.closed = true
	srv.lifecycle.Unlock()
	srv.wg.Wait()

	var errs []error
	if srv.server != nil {
		errs = append(errs, srv.server.Close())
	}
	srv.conns.close()
	for _, c := range srv.owned {
		errs = append(errs, c.Close())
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

// background runs fn under the service's lifetime, so Close waits for it.
func (srv *server) background(fn func()) {
	srv.lifecycle.Lock()
	if srv.closed {
		srv.lifecycle.Unlock()
		return
	}
	srv.wg.Add(1)
	srv.lifecycle.Unlock()
	go func() {
		defer srv.wg.Done()
		fn()
	}()
}

// wake asks for a pass now, without blocking if one is owed already.
func (srv *server) wake() {
	select {
	case srv.nudge <- struct{}{}:
	default:
	}
}

// wakeSoon runs a pass once the roster has had settle to show itself again.
func (srv *server) wakeSoon() {
	srv.background(func() {
		select {
		case <-srv.ctx.Done():
		case <-time.After(srv.settle):
			srv.wake()
		}
	})
}

func (srv *server) reconcileLoop() {
	ticker := time.NewTicker(srv.reconcileEv)
	defer ticker.Stop()
	srv.wake()
	for {
		select {
		case <-srv.ctx.Done():
			return
		case <-ticker.C:
		case <-srv.nudge:
		}
		if err := srv.reconcile(srv.ctx); err != nil && srv.ctx.Err() == nil {
			logger.Errorf("reconciling: %s", err)
		}
	}
}

// watchRoster wakes the upkeep when the roster changes, or when this node comes to
// lead, rather than leaving a new peer, or a cloud's first ring after boot or a
// failover, to wait out the reconcile interval.
func (srv *server) watchRoster() {
	last, led := srv.roster(), srv.storage.Leading()
	for {
		select {
		case <-srv.ctx.Done():
			return
		case <-time.After(rosterPoll):
		}
		now, leads := srv.roster(), srv.storage.Leading()
		if !slices.Equal(now, last) || (leads && !led) {
			srv.wake()
		}
		last, led = now, leads
	}
}

// roster is the keyring's nodes as libp2p discovery finds them serving it, this node
// included, sorted, at most maxPeers.
func (srv *server) roster() []string {
	peers := []string{srv.self()}
	for _, p := range service.Serving(srv.instance.Peer(), Protocol) {
		if s := p.String(); !slices.Contains(peers, s) && len(peers) < maxPeers {
			peers = append(peers, s)
		}
	}
	slices.Sort(peers)
	return peers
}

func (srv *server) self() string { return srv.host.ID().String() }

func (srv *server) keyringAt(to peer.ID) (keyringv1connect.KeyringServiceClient, error) {
	c, err := srv.conns.get(to)
	if err != nil {
		return nil, err
	}
	return keyringv1connect.NewKeyringServiceClient(c.HTTP(), c.URL(), codec.Option()), nil
}

func (srv *server) dealerAt(to peer.ID) (keyringv1connect.DealerServiceClient, error) {
	c, err := srv.conns.get(to)
	if err != nil {
		return nil, err
	}
	return keyringv1connect.NewDealerServiceClient(c.HTTP(), c.URL(), codec.Option()), nil
}

// peers holds one p2p/rpc client per peer, opened on first use.
type peers struct {
	host host.Host
	mu   sync.Mutex
	open map[peer.ID]*rpc.Client
}

func (p *peers) get(to peer.ID) (*rpc.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.open[to]; ok {
		return c, nil
	}
	c, err := rpc.NewClient(p.host, to, Protocol)
	if err != nil {
		return nil, err
	}
	p.open[to] = c
	return c, nil
}

func (p *peers) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, c := range p.open {
		c.Close()
		delete(p.open, id)
	}
}
