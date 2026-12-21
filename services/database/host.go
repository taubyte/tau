package database

import (
	"context"
	gosql "database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	ds "github.com/ipfs/go-datastore"
	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/pkg/database"
	"github.com/taubyte/tau/pkg/database/engines/sql/distributed/swarm"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/raft"
	cm "github.com/taubyte/tau/services/cm/client"
	vault "github.com/taubyte/tau/services/vault/client"
)

// Service is the database service as an instance runs it.
type Service interface {
	service.Service

	// Local is this service as the compute tier's kv seam, with no stream.
	Local() wasmtier.KVs

	// Held is how many databases this node has resident.
	Held() int
}

// Config is the operator's: how often this node reconsiders what it holds, and how
// many databases it keeps resident for how long. Zero is each one's default.
type Config struct {
	Sweep       time.Duration `yaml:"sweep"`
	MaxResident int           `yaml:"max_resident"`
	Idle        time.Duration `yaml:"idle"`

	// Databases is the external engines a workload's `database:` may name, each over
	// the database/sql driver it connects with. A driver is linked into the binary by
	// whoever builds it (cmd/taud, dream). Empty is DefaultDatabases.
	Databases []Database `yaml:"databases"`
}

// ErrNoConsensus is an instance that opens no raft groups, so no ledger can be
// ordered.
var ErrNoConsensus = errors.New("database: this instance opens no raft groups, so a ledger has no group to live in")

var logger = logging.Logger("tau.database")

// retentionPoll is how often a database rereads the region's retention.
const retentionPoll = time.Minute

func (s *server) Descriptor() service.Descriptor { return Descriptor }

// Start runs the database service on its node: each database a replicated store of
// its own on the peer, each ledger a raft group the node opens, what it holds read
// off the peer's disk, its declarations through manifests in the node's region, and
// its fleet what the discovery beside it sees.
func (s *server) Start(ctx context.Context) error {
	h, cfg := s.h, s.section
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return ErrNoConsensus
	}
	ledgers, err := NewRaftLedgers(groups, LedgerBudget)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	region := cm.New(h.Peer()).Settings()
	s.region = region
	replicas := &replicas{Node: h.Peer(), region: region, open: map[string]kvdb.Instance{}}
	copies, err := NewCopies(replicas, ledgers, replicas)
	if err != nil {
		return err
	}
	registry := database.NewRegistry()
	if err := registerOwn(ctx, registry, copies.Entries); err != nil {
		return err
	}
	if err := registerExternal(ctx, registry, cfg.Databases, gosql.Drivers()); err != nil {
		return err
	}
	var bus swarm.PubSub
	if m := h.Peer().Messaging(); m != nil {
		bus = m
	}
	// THE MESH OUTLIVES THE CALL THAT STARTED IT, so it takes no cancellation from it.
	mesh, err := registerSQL(context.WithoutCancel(ctx), registry, h.Root(), h.Peer().Host(), bus)
	if err != nil {
		return err
	}
	if mesh != nil {
		s.owned = append(s.owned, mesh)
	}
	secrets := vault.New(h.Peer())
	s.secrets = secrets
	s.owned = append(s.owned, secrets)

	opts := []option{
		withEngines(registry),
		withConsensus(database.CRDT, database.Raft),
		withHoldings(copies),
		withClock(h.Now),
		withSweep(cfg.Sweep),
	}
	if cfg.MaxResident != 0 {
		opts = append(opts, withMaxResident(cfg.MaxResident))
	}
	if cfg.Idle != 0 {
		opts = append(opts, withIdle(cfg.Idle))
	}
	if err := s.assemble(h, opts...); err != nil {
		return err
	}
	// THE REGION'S FLOOR IS CM'S, wherever cm runs and whenever it starts, and a node
	// does not compute placement before it has heard it: it listens once it has, so
	// discovery names it only then.
	waiting, stop := context.WithCancel(ctx)
	// THE WAIT FIRST, THEN THE CONNECTIONS BEFORE THE GROUPS UNDER THEM, and the stores
	// last: a ledger's connection is a prefix over a group.
	s.owned = append(s.owned, cancelling(stop), ledgers, replicas, region)
	go s.listenOnceHeard(ctx, waiting, region, h)
	return nil
}

// listenOnceHeard serves once the region's settings are heard, until Close.
func (s *server) listenOnceHeard(ctx, waiting context.Context, region *cm.Settings, h service.Host) {
	if _, err := region.Wait(waiting); err != nil {
		return
	}
	if err := s.serve(ctx); err != nil {
		if !s.closed.Load() {
			logger.Errorf("listening: %v", err)
		}
		return
	}
	h.Serve(Descriptor.Protocol, s)
}

// cancelling ends a wait when closed.
type cancelling context.CancelFunc

func (c cancelling) Close() error { c(); return nil }

// replicas is every database's store on this peer, each opened once, following the
// region's retention, and closed with the service.
type replicas struct {
	peer.Node
	region *cm.Settings

	mu   sync.Mutex
	open map[string]kvdb.Instance
}

var (
	_ Stores = (*replicas)(nil)
	_ Disk   = (*replicas)(nil)
)

func (r *replicas) at(name string) (kvdb.Instance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if db, ok := r.open[name]; ok {
		return db, nil
	}
	var db kvdb.Instance
	db, err := pkgkvdb.Open(r.Node, name,
		pkgkvdb.WithLogger(logger),
		pkgkvdb.WithRetentionFrom(cm.Retention{Source: r.region, Service: Descriptor.Name}, retentionPoll),
		pkgkvdb.WithOnClose(func() { r.forget(name, db) }))
	if err != nil {
		return nil, fmt.Errorf("database: opening the store for %s: %w", name, err)
	}
	r.open[name] = db
	return db, nil
}

// forget drops name only while it is still db: a second Close of a store already
// reopened must not drop the new one.
func (r *replicas) forget(name string, db kvdb.Instance) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.open[name] == db {
		delete(r.open, name)
	}
}

func (r *replicas) Store(name string) (database.Store, error) {
	db, err := r.at(name)
	if err != nil {
		return nil, err
	}
	return rows{db}, nil
}

// Release opens the store only to destroy it: a restarted node holds bytes it never
// opened.
func (r *replicas) Release(ctx context.Context, name string) error {
	db, err := r.at(name)
	if err != nil {
		return err
	}
	destroyer, ok := db.(interface {
		Destroy(context.Context) error
	})
	if !ok {
		return errors.New("database: this store cannot release a database it holds")
	}
	return destroyer.Destroy(ctx)
}

func (r *replicas) Holding(ctx context.Context, path string) (bool, error) {
	return pkgkvdb.Holding(ctx, r.Node, path)
}

func (r *replicas) Paths(ctx context.Context, under string, depth int) ([]string, error) {
	return pkgkvdb.Paths(ctx, r.Node, under, depth)
}

func (r *replicas) Close() error {
	r.mu.Lock()
	open := make([]kvdb.Instance, 0, len(r.open))
	for _, db := range r.open {
		open = append(open, db)
	}
	r.mu.Unlock()
	for _, db := range open {
		db.Close()
	}
	return nil
}

// rows is a replicated store as one database's entries, telling "not there" from
// "could not look".
type rows struct{ db kvdb.Instance }

func (r rows) Get(ctx context.Context, key string) ([]byte, bool, error) {
	v, err := r.db.Get(ctx, key)
	switch {
	case err == nil:
		return v, true, nil
	case errors.Is(err, ds.ErrNotFound):
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("database: reading a row: %w", err)
	}
}

func (r rows) Put(ctx context.Context, key string, value []byte) error {
	return r.db.Put(ctx, key, value)
}

func (r rows) Delete(ctx context.Context, key string) error {
	if err := r.db.Delete(ctx, key); err != nil && !errors.Is(err, ds.ErrNotFound) {
		return err
	}
	return nil
}

func (r rows) List(ctx context.Context, prefix string) ([]string, error) {
	return r.db.List(ctx, prefix)
}
