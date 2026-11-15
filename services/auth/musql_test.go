package auth

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samyfodil/musql/boost"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	sqlsyncv1 "github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1/sqlsyncv1connect"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/auth/orgs"
)

// finding is discovery naming the peers it is given.
type finding []libp2ppeer.ID

func (f finding) Find(protocol.ID) discovery.Resolver { return discovery.Static(f...) }

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// Auth started on its node keeps its orgs in its own database and serves them, and
// their sync with the other auth nodes, on its own protocol.
func TestAuthServesItsOrgsAndTheirSyncOnItsProtocol(t *testing.T) {
	mn := peertest.Net(t)
	n := newNode(t, mn, shared{})
	s := New()
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context(), n))

	other := mn.Mock(t.Context())
	t.Cleanup(other.Close)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, other.Host().Connect(t.Context(), libp2ppeer.AddrInfo{ID: n.ID(), Addrs: n.Host().Addrs()}))
	conn, err := rpc.NewClient(other.Host(), n.ID(), Protocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)

	orgsClient := authv1connect.NewOrgServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	_, err = orgsClient.ListOrgs(t.Context(), connect.NewRequest(&authv1.ListOrgsRequest{}))
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "%v", err)

	sync := sqlsyncv1connect.NewSQLSyncServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	_, err = sync.ExchangeVV(t.Context(), connect.NewRequest(&sqlsyncv1.ExchangeVVRequest{Database: Database}))
	require.NoError(t, err)
	_, err = sync.ExchangeVV(t.Context(), connect.NewRequest(&sqlsyncv1.ExchangeVVRequest{Database: "elsewhere"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestAnOrgsCallerIsTheUserItsTokenNames(t *testing.T) {
	f := newFx(t)
	alice, token := f.local("alice", authv1.Role_ROLE_MEMBER, authv1.Capability_CAPABILITY_LOGIN)
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	user, err := callers{f.s}.Caller(t.Context(), h)
	require.NoError(t, err)
	require.Equal(t, alice.GetId(), user)

	h.Set("Authorization", "Bearer not-a-token")
	_, err = callers{f.s}.Caller(t.Context(), h)
	require.Error(t, err)
	require.Equal(t, f.now, clock{f.s}.Now(), "the orgs read another clock than the service's")
}

// unsettled is a leader that has not yet applied all committed before it led.
type unsettled struct{ *raft.MockCluster }

func (unsettled) Settled() bool { return false }

// A member writes only as a settled leader whose database holds what the snapshot
// it was restored from held.
func TestAMemberWritesOnlyOnceSettledAndHoldingItsSnapshot(t *testing.T) {
	ctx := t.Context()
	p := peertest.Net(t).Mock(ctx)
	t.Cleanup(p.Close)
	db, err := openDB(ctx, t.TempDir(), raft.MockGroups{}, p.Host(), finding{})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	err = personal(ctx, db, "u1", "alice")
	require.NoError(t, err)

	mark, err := db.quorum.Mark()
	require.NoError(t, err)
	behind := newQuorum()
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

// apart finds no other auth node until the sides meet.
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

// sidesOf is n auth nodes' orgs databases, each a raft group of one leading and
// writing alone, their sync served on auth's protocol and each finding all once
// met is set.
func sidesOf(t *testing.T, n int, met *atomic.Bool) ([]*authDB, []host.Host) {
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
	var dbs []*authDB
	for _, h := range hosts {
		db, err := openDB(ctx, t.TempDir(), raft.MockGroups{}, h, apart{met: met, all: all})
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })
		mux := http.NewServeMux()
		db.sync.Mount(mux)
		srv, err := rpc.Listen(ctx, h, Protocol, mux)
		require.NoError(t, err)
		t.Cleanup(func() { srv.Close() })
		dbs = append(dbs, db)
	}
	return dbs, hosts
}

// Two groups of auth nodes that wrote apart converge once they meet, through
// musql's anti-entropy on auth's protocol (D93): both orgs reach both sides, and a
// name both took ends up one org, the same on each.
func TestTwoSidesThatWroteApartConverge(t *testing.T) {
	ctx := t.Context()
	var met atomic.Bool
	dbs, _ := sidesOf(t, 2, &met)
	sides := []*orgs.Orgs{orgs.New(dbs[0].tables, wallClock{}, nil), orgs.New(dbs[1].tables, wallClock{}, nil)}

	err := personal(ctx, dbs[0], "u1", "alice")
	require.NoError(t, err)
	err = personal(ctx, dbs[1], "u2", "bob")
	require.NoError(t, err)
	_, err = sides[0].CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	_, err = sides[1].CreateOrg(ctx, "u2", "acme")
	require.NoError(t, err, "the other side took the same name while apart")
	met.Store(true)

	names := func(o *orgs.Orgs, user string) string {
		gs, err := o.Orgs(ctx, user)
		if err != nil {
			return err.Error()
		}
		out := ""
		for _, g := range gs {
			out += g.Name + "=" + g.ID + ";"
		}
		return out
	}
	require.Eventually(t, func() bool {
		return names(sides[0], "u1")+names(sides[0], "u2") == names(sides[1], "u1")+names(sides[1], "u2") &&
			countOrgs(ctx, t, sides[0]) == 3 && countOrgs(ctx, t, sides[1]) == 3
	}, 30*time.Second, 50*time.Millisecond, "the sides never converged: a=%s|%s b=%s|%s",
		names(sides[0], "u1"), names(sides[0], "u2"), names(sides[1], "u1"), names(sides[1], "u2"))
}

// Each anti-entropy call an auth node makes is answered by the other from its
// orgs database, and refused for any other database or peer.
func TestAuthNodesAnswerEachOthersSyncCalls(t *testing.T) {
	ctx := t.Context()
	var met atomic.Bool
	met.Store(true)
	dbs, hosts := sidesOf(t, 2, &met)
	err := personal(ctx, dbs[0], "u1", "alice")
	require.NoError(t, err)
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

	conn, err := rpc.NewClient(hosts[1], hosts[0].ID(), Protocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	elsewhere := sqlsyncv1connect.NewSQLSyncServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	_, err = elsewhere.GetOps(ctx, connect.NewRequest(&sqlsyncv1.GetOpsRequest{Database: "elsewhere"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = elsewhere.ExchangeAcks(ctx, connect.NewRequest(&sqlsyncv1.ExchangeAcksRequest{Database: "elsewhere"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = elsewhere.GetSnapshot(ctx, connect.NewRequest(&sqlsyncv1.GetSnapshotRequest{Database: "elsewhere"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = elsewhere.GetSnapshot(ctx, connect.NewRequest(&sqlsyncv1.GetSnapshotRequest{Database: Database, Part: 99}))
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
	_, err := openDB(ctx, t.TempDir(), refusing{}, h, finding{})
	require.ErrorContains(t, err, "no group opens here")

	file := filepath.Join(t.TempDir(), "a file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err = openDB(ctx, file, raft.MockGroups{}, h, finding{})
	require.ErrorContains(t, err, "directory")
}

// countOrgs is how many orgs a side holds in its table, contested names held back.
func countOrgs(ctx context.Context, t *testing.T, o *orgs.Orgs) int {
	t.Helper()
	n := 0
	for _, user := range []string{"u1", "u2"} {
		gs, err := o.Orgs(ctx, user)
		require.NoError(t, err)
		n += len(gs)
	}
	return n
}

// personal makes user's personal org in db, as making their account does.
func personal(ctx context.Context, db *authDB, user, username string) error {
	return db.tables.Write(ctx, func(tx *boost.Tx) error {
		return orgs.New(db.tables, wallClock{}, nil).InsertPersonal(ctx, tx, user, username)
	})
}
