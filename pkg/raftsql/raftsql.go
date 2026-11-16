// Package raftsql is a musql database in Leader mode on a raft group of the nodes
// running one service: the group's leader writes it, every commit goes through the
// group's log, and every member applies the log. musql's anti-entropy runs between
// the members on the service's own protocol, which heals a split group and catches
// up a member restored from a snapshot.
//
// A commit made through Write names the keys it changed, and every member tells
// Changes about them once it has applied the commit, so readers caching answers
// read from those rows are told. A change that reaches the tables any other way,
// anti-entropy, a snapshot or an image, is told as a Reset: musql's change feed
// names its rows by encoded key, which says nothing of the keys readers hold.
package raftsql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/samyfodil/musql/boost"
	"github.com/samyfodil/musql/engine"
	"github.com/samyfodil/musql/replication"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/proto/codec"
	sqlsyncv1 "github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1/sqlsyncv1connect"
	"github.com/taubyte/tau/pkg/raft"
)

// proposeTimeout is how long a commit waits for the group: musql proposes without
// a deadline.
const proposeTimeout = 10 * time.Second

// Changes is told what an applied commit changed, on every member.
// *protocolcache.Server is one.
type Changes interface {
	// Changed is a key a commit's writer named.
	Changed(key string)
	// Reset is everything, after the member was restored from a snapshot.
	Reset()
}

// Config is what a database is opened from.
type Config struct {
	// Root is the directory the database is kept under.
	Root string
	// Name is the database's file, its raft group and the name its copies sync
	// under.
	Name string
	// Protocol is the service's own: its anti-entropy runs between the nodes
	// discovery finds on it.
	Protocol protocol.ID
	Groups   raft.Groups
	Host     host.Host
	Peers    service.Finder
	// Changes is told what each applied commit changed; nil tells nothing.
	Changes Changes
}

// Database is one musql database on a raft group.
type Database struct {
	db     *sql.DB
	fast   *boost.DB
	group  raft.Cluster
	quorum *quorum
	sync   *musqlSync

	// writing serializes Write, so the keys a commit names are its own.
	writing sync.Mutex
}

// Open opens the database under c.Root, its group on c.Groups.
func Open(ctx context.Context, c Config) (*Database, error) {
	if c.Root == "" {
		return nil, fmt.Errorf("raftsql: %s has no root to be kept in", c.Name)
	}
	if c.Peers == nil {
		return nil, fmt.Errorf("raftsql: %s has no discovery to find the nodes it syncs with", c.Name)
	}
	dir := filepath.Join(c.Root, c.Name)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("raftsql: making %s's directory: %w", c.Name, err)
	}
	q := newQuorum(c.Changes)
	ms := &musqlSync{name: c.Name, protocol: c.Protocol, host: c.Host, peers: c.Peers, clients: map[peer.ID]sqlsyncv1connect.SQLSyncServiceClient{}}
	opts := []replication.Option{replication.Leader(q.writes, q.musql), replication.WithTransport(ms.attach)}
	if c.Changes != nil {
		opts = append(opts, replication.WithChanges(elsewhere{q}))
	}
	db, err := replication.Open(ctx, filepath.Join(dir, c.Name+".db"), opts...)
	if err != nil {
		return nil, fmt.Errorf("raftsql: opening %s: %w", c.Name, err)
	}
	fast, err := replication.Boost(db)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("raftsql: opening %s: %w", c.Name, err), db.Close())
	}
	// The group opens after the database: its log replays into it.
	group, err := c.Groups.Group(c.Name, raft.WithEntries(q))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("raftsql: opening %s's group: %w", c.Name, err), fast.Close(), db.Close())
	}
	q.cluster = group
	return &Database{db: db, fast: fast, group: group, quorum: q, sync: ms}, nil
}

// SQL is the database for reading, and for writing commits that name no keys: a
// database that tells Changes is written through Write alone.
func (d *Database) SQL() *sql.DB { return d.db }

// Reads is the database read through boost.
func (d *Database) Reads() *boost.DB { return d.fast }

// Group is the database's raft group: who leads it is who writes.
func (d *Database) Group() raft.Cluster { return d.group }

// Mount answers the other members' anti-entropy on mux.
func (d *Database) Mount(mux *http.ServeMux) { d.sync.Mount(mux) }

// Write runs fn in one transaction and commits it naming the keys fn says it
// changed, run again while another commit lands during it. Run on any member but
// the writer, it fails with replication.ErrNotWriter.
func (d *Database) Write(ctx context.Context, fn func(*boost.Tx) ([]string, error)) error {
	d.writing.Lock()
	defer d.writing.Unlock()
	deadline := time.Now().Add(engine.BusyTimeout)
	delay := time.Millisecond
	for {
		err := d.once(ctx, fn)
		if !errors.Is(err, engine.ErrBusy) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return err
		}
		delay = min(2*delay, 5*time.Millisecond)
	}
}

func (d *Database) once(ctx context.Context, fn func(*boost.Tx) ([]string, error)) error {
	tx, err := d.fast.Begin(ctx, nil)
	if err != nil {
		return err
	}
	changed, err := fn(tx)
	if err != nil {
		return errors.Join(err, tx.Rollback())
	}
	d.quorum.naming(changed)
	defer d.quorum.naming(nil)
	return tx.Commit()
}

// Close closes the group and the database, boost's connections before the
// replication behind them.
func (d *Database) Close() error {
	return errors.Join(d.group.Close(), d.fast.Close(), d.db.Close())
}

// quorum is the database's side of its group: the group's Entries, handing every
// committed entry to musql's Quorum and its keys to Changes, and musql's answer, at
// every commit, to whether this node writes.
type quorum struct {
	musql   *replication.Quorum
	cluster raft.Cluster
	changes Changes

	// changed is what the commit being made names; Write sets it around Commit.
	changed atomic.Pointer[[]string]

	// applying is how many log entries are being applied now, whose keys the
	// entries themselves name.
	applying atomic.Int64

	// need is what the snapshot this member was restored from had applied, which
	// the database must hold before this member writes; nil when it was restored
	// from none.
	need atomic.Pointer[replication.VersionVector]
}

var _ raft.Entries = (*quorum)(nil)

func newQuorum(changes Changes) *quorum {
	q := &quorum{changes: changes}
	q.musql = replication.NewQuorum(q.propose)
	return q
}

func (q *quorum) naming(changed []string) {
	if changed == nil {
		q.changed.Store(nil)
		return
	}
	q.changed.Store(&changed)
}

func (q *quorum) propose(_ context.Context, ops []byte) error {
	e := &sqlsyncv1.Entry{Ops: ops}
	if changed := q.changed.Load(); changed != nil {
		e.Keys = *changed
	}
	entry, err := e.MarshalVT()
	if err != nil {
		return err
	}
	return q.cluster.Propose(entry, proposeTimeout)
}

// writes is asked with the committing transaction's write lock held, so it never
// waits on the log: an entry it waited for could not apply under that lock.
// Settled says without waiting what a barrier would.
func (q *quorum) writes() bool {
	if !q.cluster.Settled() {
		return false
	}
	need := q.need.Load()
	return need == nil || q.musql.Covers(*need)
}

func (q *quorum) Apply(ctx context.Context, entry []byte) error {
	var e sqlsyncv1.Entry
	if err := codec.Decode(entry, &e); err != nil {
		return err
	}
	q.applying.Add(1)
	err := q.musql.Apply(ctx, e.GetOps())
	q.applying.Add(-1)
	if err != nil {
		return err
	}
	if q.changes != nil {
		for _, key := range e.GetKeys() {
			q.changes.Changed(key)
		}
	}
	return nil
}

func (q *quorum) Mark() ([]byte, error) {
	return (&sqlsyncv1.Frontier{Sites: q.musql.Frontier()}).MarshalVT()
}

func (q *quorum) Restored(mark []byte) error {
	var f sqlsyncv1.Frontier
	if err := codec.Decode(mark, &f); err != nil {
		return err
	}
	need := replication.VersionVector(f.GetSites())
	q.need.Store(&need)
	if q.changes != nil {
		q.changes.Reset()
	}
	return nil
}

// elsewhere is musql's change feed, telling Changes of what reached the tables
// other than through the log: anti-entropy, a snapshot, an image. What the log
// applies, its entry names; a change arriving while an entry applies is taken
// for the entry's.
type elsewhere struct{ q *quorum }

func (e elsewhere) Changed(string, [][]byte) {
	if e.q.applying.Load() == 0 {
		e.q.changes.Reset()
	}
}
