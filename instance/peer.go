package instance

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/p2p/peer"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/raft"
)

// A node is made from its peer. Whatever a service's backing is built from is the
// peer's host and gossip, and the service's own scope of the peer: its datastore and
// blocks, and the replicated databases and raft groups kept in them. This file is
// where the node makes them; nothing is handed in.

// retentionPoll is how often a database rereads the T it writes under. A node that
// reads a change late is safe: every write carries the retention it was written under.
const retentionPoll = time.Minute

// databases is every replicated database a service on this node has open, one per
// name: two opens of one name over one store would be two replicas of it.
type databases struct {
	peer.Node
	opener opener

	mu   sync.Mutex
	open map[string]kvdb.Instance
}

// opener opens a database by name in place of the peer, for a test.
type opener interface {
	Open(name string, retention kvdb.Retention) (kvdb.Instance, error)
}

func newDatabaseSet(p peer.Node, o opener) *databases {
	return &databases{Node: p, opener: o, open: map[string]kvdb.Instance{}}
}

// at is the database called name, opened on first ask to follow retention.
func (d *databases) at(name string, retention kvdb.Retention) (kvdb.Instance, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if db, ok := d.open[name]; ok {
		return db, nil
	}
	var db kvdb.Instance
	var err error
	if d.opener != nil {
		db, err = d.opener.Open(name, retention)
	} else {
		opts := []pkgkvdb.OpenOption{
			pkgkvdb.WithLogger(logger),
			pkgkvdb.WithRebroadcast(rebroadcastSeconds * time.Second),
			pkgkvdb.WithOnClose(func() { d.forget(name, db) }),
		}
		if retention != nil {
			opts = append(opts, pkgkvdb.WithRetentionFrom(retention, retentionPoll))
		}
		db, err = pkgkvdb.Open(d.Node, name, opts...)
	}
	if err != nil {
		return nil, err
	}
	d.open[name] = db
	return db, nil
}

// Database is the service's database called name.
func (d *databases) Database(name string, retention kvdb.Retention) (kvdb.Instance, error) {
	return d.at(name, retention)
}

// forget drops name only while it is still db: a second Close of a database already
// reopened must not drop the new one.
func (d *databases) forget(name string, db kvdb.Instance) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.open[name] == db {
		delete(d.open, name)
	}
}

func (d *databases) Close() error {
	d.mu.Lock()
	open := make([]kvdb.Instance, 0, len(d.open))
	for _, db := range d.open {
		open = append(open, db)
	}
	d.mu.Unlock()
	for _, db := range open {
		db.Close()
	}
	return nil
}

// Holding is whether this node has bytes for path, without opening it.
func (d *databases) Holding(ctx context.Context, path string) (bool, error) {
	return pkgkvdb.Holding(ctx, d.Node, path)
}

// Paths is what this node holds below under, cut to depth segments.
func (d *databases) Paths(ctx context.Context, under string, depth int) ([]string, error) {
	return pkgkvdb.Paths(ctx, d.Node, under, depth)
}

// groups opens the consensus groups a service on this node asks for, each group's
// members whichever nodes open its namespace, found by discovery. What a group keeps
// is in the datastore of peer, the service's scope of the node.
type groups struct {
	n    *Instance
	peer peer.Node
}

func (g groups) Group(namespace string, opts ...raft.Option) (raft.Cluster, error) {
	if g.n.opts.groups != nil {
		return g.n.opts.groups.Group(namespace, opts...)
	}
	return raft.New(g.peer, namespace, append(append(g.n.cfg.Raft.Options(), raft.WithClientRetry(g.n.cfg.Clients.Retry)), opts...)...)
}

// ErrNoRoot is a node asked for what lives in a directory and given none.
var ErrNoRoot = errors.New("node: this needs the node's own directory, and Config.Root names none")
