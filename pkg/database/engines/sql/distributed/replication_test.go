package distributed_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/database"
	"github.com/taubyte/tau/pkg/database/engines/sql/distributed"
	"github.com/taubyte/tau/pkg/raft"
)

// One database on two engines joined by musql's in-memory network. The guest's schema
// (an integer key and a UNIQUE column, created after open) is what replicates.

// meshed is a sync option that joins every engine handed one to one network,
// and the topics it was asked for.
func meshed(t *testing.T, net *replication.MemNetwork, node string, topics *[]string) distributed.Option {
	t.Helper()
	return distributed.WithSync(func(topic string) replication.Option {
		*topics = append(*topics, topic)
		return replication.WithTransport(func(_ context.Context, s *replication.Syncer) (replication.Transport, error) {
			return net.AddNode(replication.PeerID(node), s.OpSource()), nil
		})
	})
}

func TestAWriteOnOneNodeIsReadOnTheOther(t *testing.T) {
	net := replication.NewMemNetwork()
	var topics []string

	left, err := distributed.New(distributed.InDir(t.TempDir()), meshed(t, net, "left", &topics))
	require.NoError(t, err)
	right, err := distributed.New(distributed.InDir(t.TempDir()), meshed(t, net, "right", &topics))
	require.NoError(t, err)

	ctx := context.Background()
	spec := ledger(t)
	spec.Consensus = database.CRDT

	l, err := left.Open(ctx, spec)
	require.NoError(t, err)
	defer l.Close()
	r, err := right.Open(ctx, spec)
	require.NoError(t, err)
	defer r.Close()

	require.Equal(t, []string{"tau/sql/acme/prod/sql/ledger", "tau/sql/acme/prod/sql/ledger"}, topics,
		"both copies of one database sync on one topic, named by the database")

	lc := l.(database.SQLConn)
	_, err = lc.Exec(ctx, `CREATE TABLE entries (id INTEGER PRIMARY KEY, payee TEXT UNIQUE, amount INTEGER)`)
	require.NoError(t, err)
	_, err = lc.Exec(ctx, `INSERT INTO entries(payee, amount) VALUES(?, ?)`, "alice", 42)
	require.NoError(t, err)

	rc := r.(database.SQLConn)
	require.Eventually(t, func() bool {
		rows, err := rc.Query(ctx, `SELECT payee, amount FROM entries`)
		if err != nil {
			return false // the table itself has not arrived yet
		}
		defer rows.Close()
		var payee string
		var amount int64
		return rows.Next() && rows.Scan(&payee, &amount) == nil && payee == "alice" && amount == 42
	}, 20*time.Second, 100*time.Millisecond, "the row written on one node never reached the other")
}

func TestADatabaseIsServedOnlyWithTheConsensusItDeclared(t *testing.T) {
	e, err := distributed.New(distributed.InDir(t.TempDir()))
	require.NoError(t, err)

	spec := ledger(t)
	spec.Consensus = database.Raft
	_, err = e.Open(context.Background(), spec)
	require.ErrorIs(t, err, distributed.ErrRaft)

	spec.Consensus = "gossip"
	_, err = e.Open(context.Background(), spec)
	require.ErrorContains(t, err, `consensus "gossip"`)
}

func TestADatabaseStopsAtItsDeclaredSize(t *testing.T) {
	e, err := distributed.New(distributed.InDir(t.TempDir()))
	require.NoError(t, err)

	spec := ledger(t)
	spec.Consensus = database.CRDT
	spec.Size = 256 << 10
	c, err := e.Open(context.Background(), spec)
	require.NoError(t, err)
	defer c.Close()

	sc := c.(database.SQLConn)
	ctx := context.Background()
	_, err = sc.Exec(ctx, `CREATE TABLE blobs (id INTEGER PRIMARY KEY, b BLOB)`)
	require.NoError(t, err)

	big := make([]byte, 64<<10)
	var full error
	for range 64 {
		if _, err := sc.Exec(ctx, `INSERT INTO blobs(b) VALUES(?)`, big); err != nil {
			full = err
			break
		}
	}
	require.ErrorContains(t, full, "database or disk is full")
}

// raftOn opens one node's raft groups, on timeouts a test can wait out.
type raftOn struct {
	node      taupeer.Node
	bootstrap time.Duration
}

func (r raftOn) Group(namespace string, opts ...raft.Option) (raft.Cluster, error) {
	fast := raft.TimeoutConfig{
		HeartbeatTimeout:   50 * time.Millisecond,
		ElectionTimeout:    50 * time.Millisecond,
		CommitTimeout:      25 * time.Millisecond,
		LeaderLeaseTimeout: 25 * time.Millisecond,
		SnapshotInterval:   time.Minute,
		SnapshotThreshold:  1000,
	}
	return raft.New(r.node, namespace, append([]raft.Option{raft.WithTimeouts(fast), raft.WithBootstrapTimeout(r.bootstrap)}, opts...)...)
}

func openRaft(t *testing.T, node taupeer.Node, bootstrap time.Duration) database.SQLConn {
	t.Helper()
	e, err := distributed.New(distributed.InDir(t.TempDir()), distributed.WithRaft(raftOn{node: node, bootstrap: bootstrap}))
	require.NoError(t, err)
	spec := ledger(t)
	spec.Consensus = database.Raft
	c, err := e.Open(t.Context(), spec)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c.(database.SQLConn)
}

func payees(ctx context.Context, c database.SQLConn) (string, error) {
	rows, err := c.Query(ctx, `SELECT id, payee FROM entries ORDER BY id`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var got string
	for rows.Next() {
		var id, payee string
		if err := rows.Scan(&id, &payee); err != nil {
			return "", err
		}
		got += id + "=" + payee + ";"
	}
	return got, rows.Err()
}

// A raft database is written by its group's leader, which checks every
// constraint, and each commit reaches the other members through the group's log
// alone: no musql transport joins them here. A member that does not lead refuses
// to write.
func TestARaftDatabaseIsWrittenByItsLeaderAndHeldByEveryMember(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	nodeA := mn.Mock(ctx)
	t.Cleanup(nodeA.Close)
	a := openRaft(t, nodeA, time.Second)

	require.Eventually(t, func() bool {
		_, err := a.Exec(ctx, `CREATE TABLE entries (id TEXT PRIMARY KEY, payee TEXT UNIQUE)`)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "the lone member never came to write")
	_, err := a.Exec(ctx, `INSERT INTO entries VALUES ('e1', 'alice')`)
	require.NoError(t, err)
	_, err = a.Exec(ctx, `INSERT INTO entries VALUES ('e2', 'alice')`)
	require.ErrorContains(t, err, "UNIQUE", "the writer let a second row take a unique value")

	nodeB := mn.Mock(ctx)
	t.Cleanup(nodeB.Close)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, nodeB.Host().Connect(ctx, peer.AddrInfo{ID: nodeA.ID(), Addrs: nodeA.Host().Addrs()}))
	b := openRaft(t, nodeB, 2*time.Second)

	require.Eventually(t, func() bool {
		got, err := payees(ctx, b)
		return err == nil && got == "e1=alice;"
	}, 10*time.Second, 20*time.Millisecond, "the member that joined never held the leader's commits")

	members := []database.SQLConn{a, b}
	var follower database.SQLConn
	require.Eventually(t, func() bool {
		for i, c := range members {
			if _, err := c.Exec(ctx, `INSERT INTO entries VALUES ('e3', 'bob')`); err == nil {
				follower = members[1-i]
				return true
			}
		}
		return false
	}, 10*time.Second, 20*time.Millisecond, "neither member came to write after the join")
	_, err = follower.Exec(ctx, `INSERT INTO entries VALUES ('e4', 'carol')`)
	require.ErrorIs(t, err, replication.ErrNotWriter)

	for _, c := range members {
		require.Eventually(t, func() bool {
			got, err := payees(ctx, c)
			return err == nil && got == "e1=alice;e3=bob;"
		}, 10*time.Second, 20*time.Millisecond, "a commit after the join never reached every member")
	}
}

// refusing is raft groups that open none.
type refusing struct{}

var errNoGroup = errors.New("no group opens here")

func (refusing) Group(string, ...raft.Option) (raft.Cluster, error) { return nil, errNoGroup }

// A raft database whose group does not open is not served, and the file it
// opened first is closed again: the next open of it succeeds.
func TestARaftDatabaseWhoseGroupDoesNotOpenIsNotServed(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	spec := ledger(t)
	spec.Consensus = database.Raft

	e, err := distributed.New(distributed.InDir(dir), distributed.WithRaft(refusing{}))
	require.NoError(t, err)
	_, err = e.Open(ctx, spec)
	require.ErrorIs(t, err, errNoGroup)

	node := peertest.Net(t).Mock(ctx)
	t.Cleanup(node.Close)
	again, err := distributed.New(distributed.InDir(dir), distributed.WithRaft(raftOn{node: node, bootstrap: 100 * time.Millisecond}))
	require.NoError(t, err)
	c, err := again.Open(ctx, spec)
	require.NoError(t, err, "the database a refused group left open could not be opened again")
	require.NoError(t, c.Close())
}

var errNoDirectory = errors.New("no directory here")

func TestWhatAnEngineCannotServeIsRefused(t *testing.T) {
	ctx := t.Context()
	e, err := distributed.New(distributed.InDir(t.TempDir()))
	require.NoError(t, err)

	spec := ledger(t)
	spec.Type = database.Document
	_, err = e.Open(ctx, spec)
	require.ErrorIs(t, err, distributed.ErrWrongType)

	homeless, err := distributed.New(func(context.Context, database.Spec) (string, error) { return "", errNoDirectory })
	require.NoError(t, err)
	_, err = homeless.Open(ctx, ledger(t))
	require.ErrorIs(t, err, errNoDirectory)

	c, err := e.Open(ctx, ledger(t))
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	sc := c.(database.SQLConn)
	_, err = sc.Query(ctx, `NOT A STATEMENT`)
	require.Error(t, err)
	_, err = sc.Exec(ctx, `NOT A STATEMENT`)
	require.Error(t, err)
}
