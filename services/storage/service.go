package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/once"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/storage/v1/storagev1connect"
	"github.com/taubyte/tau/pkg/rendezvous"
	cm "github.com/taubyte/tau/services/cm/client"
)

// Bytes is this node's blockstore as the write and read paths see it.
type Bytes interface {
	Blocks

	// Add stores content on this node, kept there until the answer is released:
	// long enough to pin it.
	Add(ctx context.Context, content io.Reader) (stored, error)

	// Fetch makes every block of root present on this node, asking from first, kept
	// there until the answer is released.
	Fetch(ctx context.Context, root cid.Cid, from libp2ppeer.ID) (stored, error)

	// Read is an object's bytes, from wherever they are held.
	Read(ctx context.Context, root cid.Cid) (io.ReadSeekCloser, error)

	// Pin keeps root's blocks on this node for ref, one reference row, until
	// Unpin. Nothing of this service deletes a block: the node deletes what no pin
	// keeps.
	Pin(ctx context.Context, ref string, root cid.Cid) error
	Unpin(ctx context.Context, ref string, root cid.Cid) error

	// Pinned is every pin this service holds on this node, by ref.
	Pinned(ctx context.Context) (map[string]cid.Cid, error)

	// Sync makes every block this node stored, and every pin, durable.
	Sync(ctx context.Context) error
}

// DefaultSweep is how often a node reconsiders which shards it holds.
const DefaultSweep = 10 * time.Second

var (
	ErrNoBytes   = errors.New("storage: no blockstore to keep bytes in")
	ErrNoShards  = errors.New("storage: nothing to open an index shard with")
	ErrNoCatalog = errors.New("storage: no catalog of the buckets that exist")
)

// Service is the storage service: the store, as an instance runs it.
type Service interface {
	service.Service
	Store
}

// New makes the storage service on its node.
func New(h service.Host) (Service, error) {
	var cfg Config
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	if h.Peer() == nil {
		return nil, errors.New("storage: no peer")
	}
	if _, err := cfg.withDefaults(); err != nil {
		return nil, err
	}
	return &server{h: h, section: cfg}, nil
}

// server is this node's part of the store: the index shards placement gives it, the
// blocks it holds, and the RPC that writes and reads both.
type server struct {
	h       service.Host
	section Config
	// node is the node this runs on: its clients' wait is how long an ask of
	// another storage node is sent again.
	node    rpc.Keeper
	host    host.Host
	self    string
	cfg     Config
	bytes   Bytes
	local   *Local
	shards  *shardSet
	catalog Catalog
	// storers is the discovery placement asks for the other storage nodes.
	storers discovery.Resolver
	clock   *Clock
	now     func() time.Time
	sweep   time.Duration
	logf    func(format string, args ...any)

	// region is the region's settings, R and K among them; see promise.
	region regionSettings

	// proofs is what the repair loop last established of each root; see
	// repair.go.
	repairMu sync.Mutex
	proofs   map[string]proof

	// keeping is held to read by a keep from its pin to its row, and to write
	// while pins are settled with rows, so a keep's pin is never taken for one a
	// crash left. asked is when collect last asked about each reference; settled
	// is when pins were last settled. See collect.go.
	keeping   sync.RWMutex
	collectMu sync.Mutex
	asked     map[string]time.Time
	settled   time.Time
	// pruned is when this node last pruned its shards (prune.go).
	pruned time.Time

	// floor is the clock floor this node keeps durably; see stamp.
	floorMu sync.Mutex
	floor   uint64

	// puts is how far each put this node took under a caller's id got.
	puts once.Writes[putting]

	// life is the service's lifetime, from serve to Close: what it starts on its
	// own runs on it.
	life context.Context

	serverOptions []rpc.ServerOption

	// running is the maintenance loop, which Close waits out before it closes
	// what the loop uses.
	running sync.WaitGroup

	// also is what Start opened for this service beside it, closed with it.
	also []io.Closer

	peersMu sync.Mutex
	peers   map[libp2ppeer.ID]*storagePeer

	startMu   sync.Mutex
	server    *rpc.Server
	stop      context.CancelFunc
	closeOnce sync.Once
	closeErr  error
	closed    atomic.Bool
}

type storagePeer struct {
	conn *rpc.Client
	svc  storagev1connect.StorageServiceClient
}

// option injects what this service is built from.
type option func(*options) error

type options struct {
	bytes   Bytes
	local   Datastore
	shards  ShardOpener
	catalog Catalog
	now     func() time.Time
	sweep   time.Duration
	logf    func(format string, args ...any)

	// region is the region's settings, R and K among them; see promise.
	region regionSettings

	serverOptions []rpc.ServerOption
}

// WithBytes is this node's blockstore. Required.
func withBytes(b Bytes) option {
	return func(o *options) error {
		if b == nil {
			return ErrNoBytes
		}
		o.bytes = b
		return nil
	}
}

// WithLocal is the node-local store the never-replicated rows live in. Required.
func withLocal(store Datastore) option {
	return func(o *options) error {
		if store == nil {
			return errors.New("storage: no local store")
		}
		o.local = store
		return nil
	}
}

// WithShards opens and closes this node's index shards. Required.
func withShards(opener ShardOpener) option {
	return func(o *options) error {
		if opener == nil {
			return ErrNoShards
		}
		o.shards = opener
		return nil
	}
}

// WithCatalog is which buckets exist, so a shard's holders keep it open. Required.
func withCatalog(c Catalog) option {
	return func(o *options) error {
		if c == nil {
			return ErrNoCatalog
		}
		o.catalog = c
		return nil
	}
}

// WithClock is the wall clock stamps and local rows are taken from.
func withClock(now func() time.Time) option {
	return func(o *options) error {
		o.now = now
		return nil
	}
}

// WithSweep is how often this node reconsiders which shards it holds.
func withSweep(d time.Duration) option {
	return func(o *options) error {
		if d <= 0 {
			return fmt.Errorf("storage: a sweep of %s never runs", d)
		}
		o.sweep = d
		return nil
	}
}

// WithLogger is where a failure no caller is told about is said.
func withLogger(logf func(format string, args ...any)) option {
	return func(o *options) error {
		if logf == nil {
			return errors.New("storage: a nil logger")
		}
		o.logf = logf
		return nil
	}
}

// WithServerOptions tunes the RPC server.
func withServerOptions(opts ...rpc.ServerOption) option {
	return func(o *options) error {
		o.serverOptions = append(o.serverOptions, opts...)
		return nil
	}
}

// assemble validates and allocates on h, the host of node, finding the other storage
// nodes by storers; serve serves.
func (s *server) assemble(h host.Host, node rpc.Keeper, storers discovery.Resolver, cfg Config, opts ...option) error {
	if h == nil {
		return errors.New("storage: no host")
	}
	if storers == nil {
		return errors.New("storage: no discovery to find the other storage nodes by")
	}
	cfg, err := cfg.withDefaults()
	if err != nil {
		return err
	}
	o := options{now: time.Now, sweep: DefaultSweep, logf: func(string, ...any) {}}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return err
		}
	}
	switch {
	case o.bytes == nil:
		return ErrNoBytes
	case o.local == nil:
		return errors.New("storage: no local store")
	case o.shards == nil:
		return ErrNoShards
	case o.catalog == nil:
		return ErrNoCatalog
	}

	local, err := NewLocal(o.local, o.now)
	if err != nil {
		return err
	}
	shards, err := newShardSet(o.shards)
	if err != nil {
		return err
	}
	s.storers, s.node, s.host, s.self, s.cfg = storers, node, h, h.ID().String(), cfg
	s.bytes, s.local, s.shards, s.catalog = o.bytes, local, shards, o.catalog
	s.clock, s.now, s.sweep, s.logf = NewClock(o.now, cfg.MaxSkew), o.now, o.sweep, o.logf
	s.serverOptions = o.serverOptions
	s.peers = map[libp2ppeer.ID]*storagePeer{}
	return nil
}

// serve serves and begins keeping this node's shards.
func (s *server) serve(ctx context.Context) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.closed.Load() {
		return errors.New("storage: closed")
	}
	if s.server != nil {
		return errors.New("storage: already started")
	}

	// THE CLOCK STARTS WHERE THE LAST RUN LEFT IT, whatever the wall clock says.
	floor, err := s.local.ClockFloor(ctx)
	if err != nil {
		return fmt.Errorf("storage: reading the clock's floor: %w", err)
	}
	s.clock.Floor(floor)
	s.floor = floor

	// What this service starts on its own runs on its lifetime, which Close ends.
	// It is set before the first request can arrive.
	life, stop := context.WithCancel(context.WithoutCancel(ctx))
	s.life = life
	server, err := rpc.Listen(ctx, s.host, Protocol, s.mount(), s.serverOptions...)
	if err != nil {
		stop()
		return fmt.Errorf("storage: listening: %w", err)
	}
	s.server, s.stop = server, stop
	s.running.Add(1)
	go func() {
		defer s.running.Done()
		s.run(life)
	}()
	return nil
}

// Close stops serving and closes every shard this node holds.
func (s *server) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.startMu.Lock()
		server, stop := s.server, s.stop
		s.server, s.stop = nil, nil
		s.startMu.Unlock()
		if stop != nil {
			stop()
		}
		if server != nil {
			s.closeErr = server.Close()
		}
		s.running.Wait()
		if s.shards != nil {
			s.closeErr = errors.Join(s.closeErr, s.shards.closeAll(context.Background()))
		}
		for _, c := range s.also {
			s.closeErr = errors.Join(s.closeErr, c.Close())
		}

		s.peersMu.Lock()
		for _, p := range s.peers {
			p.conn.Close()
		}
		s.peers = nil
		s.peersMu.Unlock()
	})
	return s.closeErr
}

func (s *server) run(ctx context.Context) {
	ticker := time.NewTicker(s.sweep)
	defer ticker.Stop()
	for {
		if err := s.reconcile(ctx); err != nil && ctx.Err() == nil {
			s.logf("storage: keeping shards: %v", err)
		}
		if err := s.repair(ctx); err != nil && ctx.Err() == nil {
			s.logf("storage: repairing copies: %v", err)
		}
		if err := s.collect(ctx); err != nil && ctx.Err() == nil {
			s.logf("storage: collecting versions: %v", err)
		}
		if err := s.settleIfDue(ctx); err != nil && ctx.Err() == nil {
			s.logf("storage: settling pins: %v", err)
		}
		if err := s.pruneIfDue(ctx); err != nil && ctx.Err() == nil {
			s.logf("storage: pruning rows: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// reconcile opens the shards placement gives this node for every bucket the catalog
// or a write has shown it, keeps those it adopted while placement gives them here, and
// closes the rest once they are handed off (handoff.go).
func (s *server) reconcile(ctx context.Context) error {
	since := s.shards.mark()
	buckets, err := s.catalog.Buckets(ctx)
	if err != nil {
		return err
	}
	seen, err := s.local.Seen(ctx)
	if err != nil {
		return err
	}
	replicas, barrier, err := s.promise(ctx)
	if err != nil {
		return err
	}
	peers := s.placement()
	keep, err := desiredShards(append(buckets, seen...), peers, replicas, s.self)
	if err != nil {
		return err
	}
	adopted, err := s.local.Adopted(ctx)
	if err != nil {
		return err
	}
	for _, shard := range adopted {
		if slices.Contains(indexHolders(shard, peers, replicas), s.self) {
			keep[shard] = struct{}{}
		}
	}
	for _, shard := range s.shards.held() {
		if _, desired := keep[shard]; !desired && !s.handedOff(ctx, shard, peers, replicas, barrier) {
			keep[shard] = struct{}{}
		}
	}
	_, closed, err := s.shards.reconcile(ctx, keep, since)
	for _, shard := range closed {
		if slices.Contains(adopted, shard) {
			err = errors.Join(err, s.local.Disown(ctx, shard))
		}
	}
	return err
}

// placement is the storage nodes, asked of discovery each time: this one, and the
// peers it finds serving storage. A node that has found nobody else yet is a region
// of one; when discovery finds the others, placement changes and the repair loop
// moves the copies (repair.go).
func (s *server) placement() []rendezvous.Peer {
	out := []rendezvous.Peer{{ID: s.self, Accepts: true}}
	for _, id := range s.storers.Known() {
		if id := id.String(); id != s.self {
			out = append(out, rendezvous.Peer{ID: id, Accepts: true})
		}
	}
	return out
}

// regionSettings is where R and K are read: cm, through a client that keeps them.
type regionSettings interface {
	Settings(ctx context.Context) (cm.Region, error)
}

// promise is R and K as the region's settings say, each capped where it is used by
// the holders placement names. A node that has not heard them refuses rather than
// computing with numbers it guessed.
func (s *server) promise(ctx context.Context) (replicas, barrier int, err error) {
	if s.region == nil {
		return 0, 0, ErrNoSettings
	}
	r, err := s.region.Settings(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: %w", ErrNoSettings, err)
	}
	return r.StorageReplicas, r.StorageBarrier, nil
}

// clockLease is how far ahead of the stamps it mints a node keeps its clock floor:
// one durable write per lease of writing, and a node back from a restart starts at
// most this far ahead of the last stamp it minted.
const clockLease = time.Second

// stamp mints the next stamp, never one below a stamp this node minted before it
// last stopped: no stamp is returned until the floor kept durably is above it. A
// wall clock that came back behind would otherwise mint a version below one this
// node already wrote, which every replica then orders first.
func (s *server) stamp(ctx context.Context) (uint64, error) {
	st, err := s.clock.Now()
	if err != nil {
		return 0, err
	}
	physical, _ := UnpackStamp(st)
	s.floorMu.Lock()
	defer s.floorMu.Unlock()
	if physical < s.floor {
		return st, nil
	}
	next := physical + uint64(clockLease/time.Millisecond)
	if err := s.local.SetClockFloor(ctx, next); err != nil {
		return 0, fmt.Errorf("storage: keeping the clock's floor: %w", err)
	}
	s.floor = next
	return st, nil
}

// indexOf is the instance's index on this node, opening its shard if placement gives
// it here and held open until release; ok is false when placement does not.
func (s *server) indexOf(ctx context.Context, a Address) (i index, release func(), ok bool, err error) {
	if i, release, ok, err := s.shards.hold(ctx, a.Bucket(), false); ok || err != nil {
		i.at = s.now()
		return i, release, ok, err
	}
	shard, err := shardOf(a.Bucket())
	if err != nil {
		return index{}, nil, false, err
	}
	replicas, _, err := s.promise(ctx)
	if err != nil {
		return index{}, nil, false, err
	}
	if !slices.Contains(indexHolders(shard, s.placement(), replicas), s.self) {
		return index{}, nil, false, nil
	}
	i, release, ok, err = s.shards.hold(ctx, a.Bucket(), true)
	i.at = s.now()
	return i, release, ok, err
}

// again sends ask, a call to another storage node, again while its answer is one the
// contract says to send again: it never reached the node, or it was Unavailable. It
// pauses as the node's clients do, for as long as they wait. Every call one storage
// node makes of another is one the other may take twice.
func (s *server) again(ctx context.Context, ask func() error) error {
	var err error
	rpc.RetryOf(s.node).Do(ctx, func() error {
		if err = ask(); rpc.Unreached(err) || connect.CodeOf(err) == connect.CodeUnavailable {
			return err
		}
		return nil
	})
	return err
}

// peer is a client of another storage node.
func (s *server) peer(id string) (storagev1connect.StorageServiceClient, error) {
	pid, err := libp2ppeer.Decode(id)
	if err != nil {
		return nil, fmt.Errorf("storage: %q is not a peer: %w", id, err)
	}
	s.peersMu.Lock()
	defer s.peersMu.Unlock()
	if s.peers == nil {
		return nil, errors.New("storage: closed")
	}
	if p, ok := s.peers[pid]; ok {
		return p.svc, nil
	}
	conn, err := rpc.NewClient(s.host, pid, Protocol)
	if err != nil {
		return nil, err
	}
	p := &storagePeer{conn: conn, svc: storagev1connect.NewStorageServiceClient(conn.HTTP(), conn.URL(), codec.Option())}
	s.peers[pid] = p
	return p.svc, nil
}
