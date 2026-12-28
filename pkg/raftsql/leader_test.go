package raftsql

import (
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	sqlsyncv1 "github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1"
	"github.com/taubyte/tau/pkg/raft"
)

// following is a member another leads, or nobody does when it says why.
type following struct {
	*raft.MockCluster
	leader libp2ppeer.ID
	none   error
}

func (following) IsLeader() bool { return false }

func (f following) Leadership() (raft.Leadership, bool) {
	lead, _ := f.MockCluster.Leadership()
	return lead, false
}

func (f following) Leader() (libp2ppeer.ID, error) { return f.leader, f.none }

// followingGroups opens following members.
type followingGroups struct{ f following }

func (g followingGroups) Group(string, ...raft.Option) (raft.Cluster, error) { return g.f, nil }

// A write reaches the node leading its database: here, nothing to send it on to;
// elsewhere, a connection to that node; once sent on, or with no leader, a refusal
// to try again.
func TestAWriteIsSentOnToTheNodeLeadingItsDatabase(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	p := mn.Mock(ctx)
	t.Cleanup(p.Close)
	other := mn.Mock(ctx)
	t.Cleanup(other.Close)

	conn, err := open(t, p, nil).Writer(nil)
	require.NoError(t, err)
	require.Nil(t, conn, "the leader writes its own")

	opened := func(f following) *Database {
		db, err := Open(ctx, Config{Root: t.TempDir(), Name: name, Protocol: proto, Groups: followingGroups{f}, Node: p})
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })
		return db
	}
	led := opened(following{MockCluster: raft.NewMockCluster(), leader: other.ID()})
	conn, err = led.Writer(http.Header{})
	require.NoError(t, err)
	require.NotNil(t, conn, "a follower sends a write on to its leader")
	conn.Close()

	sent := Sent(&sqlsyncv1.Entry{})
	require.Equal(t, "1", sent.Header().Get(SentHeader))
	_, err = led.Writer(sent.Header())
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorIs(t, err, ErrMoving, "a write sent on once is not sent round the group")
	require.ErrorContains(t, err, name)

	_, err = opened(following{MockCluster: raft.NewMockCluster(), none: errors.New("electing")}).Writer(nil)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorIs(t, err, ErrNoLeader)

	_, err = opened(following{MockCluster: raft.NewMockCluster()}).Writer(nil)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a leader that cannot be dialled is one to try again")
}
