package raftsql

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/samyfodil/musql/boost"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	sqlsyncv1 "github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1/sqlsyncv1connect"
	"github.com/taubyte/tau/pkg/raft"
)

const (
	name     = "things"
	proto    = protocol.ID("/raftsql-test/v1")
	schema   = `CREATE TABLE IF NOT EXISTS things (id TEXT PRIMARY KEY, n INTEGER NOT NULL)`
	insertTo = `INSERT INTO things (id, n) VALUES (?, ?)`
)

// finding is discovery naming the peers it is given.
type finding []libp2ppeer.ID

func (f finding) Find(protocol.ID) discovery.Resolver { return discovery.Static(f...) }

// heard is Changes, kept.
type heard struct {
	mu     sync.Mutex
	keys   []string
	resets int
}

func (h *heard) Changed(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.keys = append(h.keys, key)
}

func (h *heard) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.resets++
}

func (h *heard) told() ([]string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.keys), h.resets
}

func open(t *testing.T, h host.Host, peers finding, changes Changes) *Database {
	t.Helper()
	db, err := Open(t.Context(), Config{Root: t.TempDir(), Name: name, Protocol: proto, Groups: raft.MockGroups{}, Host: h, Peers: peers, Changes: changes})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

// insert writes a row, naming keys.
func insert(id string, n int, keys ...string) func(*boost.Tx) ([]string, error) {
	return func(tx *boost.Tx) ([]string, error) {
		if _, err := tx.Exec(context.Background(), schema); err != nil {
			return nil, err
		}
		_, err := tx.Exec(context.Background(), insertTo, id, n)
		return keys, err
	}
}

func count(t *testing.T, db *Database) int {
	t.Helper()
	var n int
	if err := db.Reads().QueryRow(t.Context(), `SELECT count(*) FROM things`).Scan(&n); err != nil {
		return -1
	}
	return n
}

// unsettled is a leader that has not yet applied all committed before it led.
type unsettled struct{ *raft.MockCluster }

func (unsettled) Settled() bool { return false }

func TestAMemberWritesOnlyOnceSettledAndHoldingItsSnapshot(t *testing.T) {
	ctx := t.Context()
	p := peertest.Net(t).Mock(ctx)
	t.Cleanup(p.Close)
	db := open(t, p.Host(), nil, nil)
	require.NoError(t, db.Write(ctx, insert("a", 1)))

	mark, err := db.quorum.Mark()
	require.NoError(t, err)
	behind := newQuorum(nil)
	behind.cluster = raft.NewMockCluster()
	require.True(t, behind.writes(), "a settled member restored from no snapshot does not write")
	require.NoError(t, behind.Restored(mark))
	require.False(t, behind.writes(), "a member holding less than its snapshot writes")
	require.NoError(t, db.quorum.Restored(mark))
	require.True(t, db.quorum.writes(), "a member holding its snapshot does not write")
	require.Error(t, behind.Restored([]byte{0xff}))

	behind.cluster = unsettled{raft.NewMockCluster()}
	behind.need.Store(nil)
	require.False(t, behind.writes(), "a leader that has not settled writes")
}

// A commit names what it changed, and the member that applies it says so; one that
// fails names nothing, and a restore from a snapshot names everything.
func TestAWriteNamesWhatItChanged(t *testing.T) {
	ctx := t.Context()
	p := peertest.Net(t).Mock(ctx)
	t.Cleanup(p.Close)
	var h heard
	db := open(t, p.Host(), nil, &h)

	require.NoError(t, db.Write(ctx, insert("a", 1, "things/a", "things")))
	keys, resets := h.told()
	require.Equal(t, []string{"things/a", "things"}, keys)
	require.Zero(t, resets, "a commit through the log, whose entry names its keys, reset every reader")
	require.Equal(t, 1, count(t, db))

	refused := errors.New("refused")
	err := db.Write(ctx, func(tx *boost.Tx) ([]string, error) {
		if _, err := insert("b", 2)(tx); err != nil {
			return nil, err
		}
		return []string{"things/b"}, refused
	})
	require.ErrorIs(t, err, refused)
	keys, _ = h.told()
	require.Equal(t, []string{"things/a", "things"}, keys, "a commit that failed named what it changed")

	_, err = db.SQL().ExecContext(ctx, insertTo, "c", 3)
	require.NoError(t, err)
	keys, _ = h.told()
	require.Len(t, keys, 2, "a commit made outside Write named the last one's keys")

	group := db.Group().(*raft.MockCluster)
	mark, err := group.Mark()
	require.NoError(t, err)
	require.NoError(t, group.Restore(mark))
	_, resets = h.told()
	require.Equal(t, 1, resets, "a restore from a snapshot told nothing")

	ctx, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, db.Write(ctx, insert("d", 4)), "a write whose caller left was made")
}

// apart finds no other node until the sides meet.
type apart struct {
	met *atomic.Bool
	all finding
}

func (a apart) Find(p protocol.ID) discovery.Resolver {
	if a.met.Load() {
		return a.all.Find(p)
	}
	return discovery.Static()
}

// sidesOf is n nodes' databases, each a raft group of one leading and writing
// alone, their sync served on the test protocol and each finding all once met is
// set.
func sidesOf(t *testing.T, n int, met *atomic.Bool) ([]*Database, []host.Host) {
	t.Helper()
	ctx := t.Context()
	mn := peertest.Net(t)
	var hosts []host.Host
	var all finding
	for range n {
		p := mn.Mock(ctx)
		t.Cleanup(p.Close)
		hosts = append(hosts, p.Host())
		all = append(all, p.ID())
	}
	require.NoError(t, mn.LinkAll())
	for _, h := range hosts[1:] {
		require.NoError(t, h.Connect(ctx, libp2ppeer.AddrInfo{ID: hosts[0].ID(), Addrs: hosts[0].Addrs()}))
	}
	var dbs []*Database
	for _, h := range hosts {
		db, err := Open(ctx, Config{Root: t.TempDir(), Name: name, Protocol: proto, Groups: raft.MockGroups{}, Host: h, Peers: apart{met: met, all: all}})
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })
		mux := http.NewServeMux()
		db.Mount(mux)
		srv, err := rpc.Listen(ctx, h, proto, mux)
		require.NoError(t, err)
		t.Cleanup(func() { srv.Close() })
		dbs = append(dbs, db)
	}
	return dbs, hosts
}

// Two groups that wrote apart converge once they meet, through musql's
// anti-entropy on the service's protocol.
func TestTwoSidesThatWroteApartConverge(t *testing.T) {
	ctx := t.Context()
	var met atomic.Bool
	dbs, _ := sidesOf(t, 2, &met)
	require.NoError(t, dbs[0].Write(ctx, insert("a", 1)))
	require.NoError(t, dbs[1].Write(ctx, insert("b", 2)))
	met.Store(true)
	require.Eventually(t, func() bool { return count(t, dbs[0]) == 2 && count(t, dbs[1]) == 2 },
		30*time.Second, 50*time.Millisecond, "the sides never converged")
}

// Each anti-entropy call a node makes is answered by the other from its database,
// and refused for any other database or peer.
func TestNodesAnswerEachOthersSyncCalls(t *testing.T) {
	ctx := t.Context()
	var met atomic.Bool
	met.Store(true)
	dbs, hosts := sidesOf(t, 2, &met)
	require.NoError(t, dbs[0].Write(ctx, insert("a", 1)))
	a := replication.PeerID(hosts[0].ID().String())
	b := dbs[1].sync

	vv, err := b.ExchangeVV(ctx, a, nil)
	require.NoError(t, err)
	require.NotEmpty(t, vv)
	var site string
	for s := range vv {
		site = s
	}
	ops, err := b.GetOps(ctx, a, site, vv[site], 10)
	require.NoError(t, err)
	require.Empty(t, ops, "ops were answered beyond the frontier")
	_, err = b.ExchangeAcks(ctx, a, replication.Acks{})
	require.NoError(t, err)
	_, err = b.GetSnapshot(ctx, a, replication.SnapshotOps, nil)
	require.NoError(t, err)
	page, err := b.GetSnapshot(ctx, a, replication.SnapshotMeta, nil)
	require.NoError(t, err)
	require.NotEmpty(t, page.Ranges)
	page, err = b.GetSnapshot(ctx, a, replication.SnapshotClock, nil)
	require.NoError(t, err)
	require.NotEmpty(t, page.Cells)
	// Once every member holds them, a node prunes its ops and says so.
	require.Eventually(t, func() bool {
		_, err := b.GetOps(ctx, a, site, 0, 10)
		return errors.Is(err, replication.ErrPruned)
	}, 30*time.Second, 50*time.Millisecond, "the ops every member holds were never pruned")
	require.NoError(t, b.PushOp(ctx, a, replication.Op{}), "a push, which the group's log carries instead")
	ch, err := b.SubscribePush(ctx)
	require.NoError(t, err)
	_, open := <-ch
	require.False(t, open, "pushes were offered")

	bad := replication.PeerID("not a peer")
	_, err = b.ExchangeVV(ctx, bad, nil)
	require.Error(t, err)
	_, err = b.GetOps(ctx, bad, site, 0, 1)
	require.Error(t, err)
	_, err = b.ExchangeAcks(ctx, bad, nil)
	require.Error(t, err)
	_, err = b.GetSnapshot(ctx, bad, replication.SnapshotOps, nil)
	require.Error(t, err)

	conn, err := rpc.NewClient(hosts[1], hosts[0].ID(), proto)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	elsewhere := sqlsyncv1connect.NewSQLSyncServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	_, err = elsewhere.ExchangeVV(ctx, connect.NewRequest(&sqlsyncv1.ExchangeVVRequest{Database: "elsewhere"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = elsewhere.GetOps(ctx, connect.NewRequest(&sqlsyncv1.GetOpsRequest{Database: "elsewhere"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = elsewhere.ExchangeAcks(ctx, connect.NewRequest(&sqlsyncv1.ExchangeAcksRequest{Database: "elsewhere"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = elsewhere.GetSnapshot(ctx, connect.NewRequest(&sqlsyncv1.GetSnapshotRequest{Database: "elsewhere"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = elsewhere.GetSnapshot(ctx, connect.NewRequest(&sqlsyncv1.GetSnapshotRequest{Database: name, Part: 99}))
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err), "a snapshot part the store does not have was answered")
}

// refusing is raft groups that open none.
type refusing struct{}

func (refusing) Group(string, ...raft.Option) (raft.Cluster, error) {
	return nil, errors.New("no group opens here")
}

func TestADatabaseThatCannotOpenIsRefused(t *testing.T) {
	ctx := t.Context()
	p := peertest.Net(t).Mock(ctx)
	t.Cleanup(p.Close)
	h := p.Host()
	peers := service.NewServed(h, nil, rpc.Retry{})
	_, err := Open(ctx, Config{Name: name, Protocol: proto, Groups: raft.MockGroups{}, Host: h, Peers: peers})
	require.ErrorContains(t, err, "no root")
	_, err = Open(ctx, Config{Root: t.TempDir(), Name: name, Protocol: proto, Groups: raft.MockGroups{}, Host: h})
	require.ErrorContains(t, err, "no discovery", "a database that could never sync is refused, not left to fail in its sync loop")
	_, err = Open(ctx, Config{Root: t.TempDir(), Name: name, Protocol: proto, Groups: refusing{}, Host: h, Peers: peers})
	require.ErrorContains(t, err, "no group opens here")

	file := filepath.Join(t.TempDir(), "a file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err = Open(ctx, Config{Root: file, Name: name, Protocol: proto, Groups: raft.MockGroups{}, Host: h, Peers: peers})
	require.ErrorContains(t, err, "directory")
}

// A change musql reports that reached the tables other than through the log
// resets every reader; one arriving while an entry applies is the entry's.
func TestAChangeFromElsewhereResetsReaders(t *testing.T) {
	var h heard
	q := newQuorum(&h)
	elsewhere{q}.Changed("things", nil)
	_, resets := h.told()
	require.Equal(t, 1, resets)
	q.applying.Add(1)
	elsewhere{q}.Changed("things", [][]byte{{1}})
	q.applying.Add(-1)
	_, resets = h.told()
	require.Equal(t, 1, resets, "a change the log was applying reset every reader")
}
