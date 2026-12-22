package database

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/samyfodil/musql/boost"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	sqlsyncv1 "github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1/sqlsyncv1connect"
)

// ANTI-ENTROPY IS WHAT A COPY THAT MISSED THE PUSH HAS. A write is pushed over
// gossip as it is made, so two copies open together never need the service;
// these open them apart, with musql's round run often or not at all, so the
// generated service is the only way a row can cross.

const entriesTopic = "tau/sql/acme/prod/ledger"

// copyOf is one copy of the database on n's mesh, running an anti-entropy round
// every interval.
func copyOf(t *testing.T, n meshNode, every time.Duration) *boost.DB {
	t.Helper()
	db, err := replication.Open(t.Context(), filepath.Join(t.TempDir(), "ledger.db"),
		replication.CRDT(), n.mesh.Sync(entriesTopic), replication.WithSyncInterval(every))
	require.NoError(t, err)
	fast, err := replication.Boost(db)
	require.NoError(t, err)
	t.Cleanup(func() {
		fast.Close()
		db.Close()
	})
	return fast
}

func write(t *testing.T, db *boost.DB) {
	t.Helper()
	_, err := db.Exec(t.Context(), `CREATE TABLE entries (id INTEGER PRIMARY KEY, payee TEXT UNIQUE, amount INTEGER)`)
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `INSERT INTO entries(payee, amount) VALUES(?, ?)`, "alice", 42)
	require.NoError(t, err)
}

func holdsTheRow(t *testing.T, db *boost.DB, why string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var payee string
		var amount int64
		err := db.QueryRow(t.Context(), `SELECT payee, amount FROM entries`).Scan(&payee, &amount)
		return err == nil && payee == "alice" && amount == 42
	}, 30*time.Second, 20*time.Millisecond, why)
}

// antiEntropyAt is the anti-entropy another node answers, dialled from n on the
// database service's protocol.
func antiEntropyAt(t *testing.T, n, of meshNode) sqlsyncv1connect.SQLSyncServiceClient {
	t.Helper()
	c, err := rpc.NewClient(n.host, of.host.ID(), Descriptor.Protocol)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return sqlsyncv1connect.NewSQLSyncServiceClient(c.HTTP(), c.URL(), codec.Option())
}

func TestALateCopyCatchesUpThroughAntiEntropy(t *testing.T) {
	left, right := meshPair(t)

	write(t, copyOf(t, left, time.Hour))
	holdsTheRow(t, copyOf(t, right, 20*time.Millisecond), "the late copy never pulled the row")
}

func TestALateCopyOfAPrunedLogTakesASnapshot(t *testing.T) {
	left, right := meshPair(t)

	write(t, copyOf(t, left, 20*time.Millisecond))

	asked := antiEntropyAt(t, right, left)
	require.Eventually(t, func() bool {
		vv, err := asked.ExchangeVV(t.Context(), connect.NewRequest(&sqlsyncv1.ExchangeVVRequest{Database: entriesTopic}))
		if err != nil || len(vv.Msg.GetVv()) == 0 {
			return false
		}
		ops, err := asked.GetOps(t.Context(), connect.NewRequest(&sqlsyncv1.GetOpsRequest{
			Database: entriesTopic, Site: vv.Msg.GetVv()[0].GetSite(), Limit: 10,
		}))
		return err == nil && ops.Msg.GetPruned()
	}, 30*time.Second, 20*time.Millisecond, "the copy alone never pruned its log")

	holdsTheRow(t, copyOf(t, right, 20*time.Millisecond), "the late copy never took the snapshot")
}

func TestEveryCallForADatabaseANodeDoesNotHoldIsNotFound(t *testing.T) {
	left, right := meshPair(t)
	asked := antiEntropyAt(t, right, left)
	ctx := t.Context()

	for call, ask := range map[string]func() error{
		"ExchangeVV": func() error {
			_, err := asked.ExchangeVV(ctx, connect.NewRequest(&sqlsyncv1.ExchangeVVRequest{Database: entriesTopic}))
			return err
		},
		"GetOps": func() error {
			_, err := asked.GetOps(ctx, connect.NewRequest(&sqlsyncv1.GetOpsRequest{Database: entriesTopic}))
			return err
		},
		"ExchangeAcks": func() error {
			_, err := asked.ExchangeAcks(ctx, connect.NewRequest(&sqlsyncv1.ExchangeAcksRequest{Database: entriesTopic}))
			return err
		},
		"GetSnapshot": func() error {
			_, err := asked.GetSnapshot(ctx, connect.NewRequest(&sqlsyncv1.GetSnapshotRequest{Database: entriesTopic}))
			return err
		},
	} {
		err := ask()
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), call)
		require.ErrorContains(t, err, ErrNotOpen.Error(), call)
	}
}

func TestASnapshotPartTheStoreDoesNotHaveIsRefused(t *testing.T) {
	left, right := meshPair(t)
	copyOf(t, left, time.Hour)

	_, err := antiEntropyAt(t, right, left).GetSnapshot(t.Context(), connect.NewRequest(&sqlsyncv1.GetSnapshotRequest{Database: entriesTopic, Part: 99}))
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

func TestAMalformedPushIsDroppedAndTheNextStillLands(t *testing.T) {
	nodes := meshOf(t, 3)
	left, right, stranger := nodes[0], nodes[1], nodes[2]
	l, r := copyOf(t, left, time.Hour), copyOf(t, right, time.Hour)

	topic, err := stranger.gossip.Join(entriesTopic)
	require.NoError(t, err)
	t.Cleanup(func() { topic.Close() })
	require.Eventually(t, func() bool {
		peers := topic.ListPeers()
		return slices.Contains(peers, left.host.ID()) && slices.Contains(peers, right.host.ID()) &&
			slices.Contains(left.gossip.ListPeers(entriesTopic), right.host.ID())
	}, 30*time.Second, 10*time.Millisecond, "the stranger, or the writer, never learned who holds the database")

	empty, err := proto.Marshal(&sqlsyncv1.Push{})
	require.NoError(t, err)
	require.NoError(t, topic.Publish(t.Context(), []byte("not a push")))
	require.NoError(t, topic.Publish(t.Context(), empty))

	write(t, l)
	holdsTheRow(t, r, "the push after the malformed ones never landed")
}

func TestAMeshIsRefusedWithoutAHostOrARouter(t *testing.T) {
	left, _ := meshPair(t)

	_, err := newMesh(nil, left.gossip)
	require.Error(t, err)
	_, err = newMesh(left.host, nil)
	require.Error(t, err)
}

var errRefused = errors.New("this router joins nothing")

// refusing is a router that joins no topic.
type refusing struct{}

func (refusing) Join(string, ...pubsub.TopicOpt) (*pubsub.Topic, error) { return nil, errRefused }

// closing joins a topic and closes it before handing it back, so nothing can
// subscribe to it.
type closing struct{ ps *pubsub.PubSub }

func (c closing) Join(topic string, opts ...pubsub.TopicOpt) (*pubsub.Topic, error) {
	t, err := c.ps.Join(topic, opts...)
	if err != nil {
		return nil, err
	}
	return t, t.Close()
}

func TestACopyThatCannotGossipIsNotOpened(t *testing.T) {
	type testCase struct {
		name   string
		router func(*pubsub.PubSub) topics
		err    error
	}
	for _, tc := range []testCase{
		{"the topic cannot be joined", func(*pubsub.PubSub) topics { return refusing{} }, errRefused},
		{"the topic cannot be subscribed to", func(ps *pubsub.PubSub) topics { return closing{ps} }, pubsub.ErrTopicClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mn := mocknet.New()
			t.Cleanup(func() { mn.Close() })
			h, err := mn.GenPeer()
			require.NoError(t, err)
			asker, err := mn.GenPeer()
			require.NoError(t, err)
			require.NoError(t, mn.LinkAll())
			ps, err := pubsub.NewGossipSub(t.Context(), h)
			require.NoError(t, err)

			m, err := newMesh(h, tc.router(ps))
			require.NoError(t, err)
			served(t, h, m)

			_, err = replication.Open(t.Context(), filepath.Join(t.TempDir(), "ledger.db"), replication.CRDT(), m.Sync(entriesTopic))
			require.ErrorIs(t, err, tc.err)

			c, err := rpc.NewClient(asker, h.ID(), Descriptor.Protocol)
			require.NoError(t, err)
			t.Cleanup(c.Close)
			_, err = sqlsyncv1connect.NewSQLSyncServiceClient(c.HTTP(), c.URL(), codec.Option()).
				ExchangeVV(t.Context(), connect.NewRequest(&sqlsyncv1.ExchangeVVRequest{Database: entriesTopic}))
			require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
		})
	}
}

// A NODE'S SQL COPIES ARE ANSWERED BESIDE ITS DATABASE SERVICE: the anti-entropy is
// on the service's own protocol, not a listener of its own.
func TestTheDatabaseServiceAnswersItsSQLCopiesAntiEntropy(t *testing.T) {
	mn := peertest.Net(t)
	m := newMachine(t, mn)
	m.beside("", groupsOn{node: m.Node, root: m.root})
	d, err := New(as{machine: m, name: Descriptor.Name})
	require.NoError(t, err)
	m.start(t, Descriptor.Name, d)
	require.NotNil(t, d.(*server).mesh, "a node with a root, a host and pubsub keeps sql")

	asker := mn.Mock(t.Context())
	t.Cleanup(asker.Close)
	require.NoError(t, mn.LinkAll())
	c, err := rpc.NewClient(asker.Host(), m.Host().ID(), Descriptor.Protocol)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	sync := sqlsyncv1connect.NewSQLSyncServiceClient(c.HTTP(), c.URL(), codec.Option())

	require.Eventually(t, func() bool {
		_, err := sync.ExchangeVV(t.Context(), connect.NewRequest(&sqlsyncv1.ExchangeVVRequest{Database: entriesTopic}))
		return connect.CodeOf(err) == connect.CodeNotFound && strings.Contains(err.Error(), ErrNotOpen.Error())
	}, 10*time.Second, 20*time.Millisecond, "the database service never answered for its sql copies")
}
