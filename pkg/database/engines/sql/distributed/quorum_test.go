package distributed

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/raft"
)

// group is a raft group of one that applies a proposal at once, and that has
// settled when told.
type group struct {
	*raft.MockCluster
	q       *quorum
	settled bool
}

func (g *group) Settled() bool { return g.settled }

func (g *group) Propose(entry []byte, _ time.Duration) error {
	return g.q.Apply(context.Background(), entry)
}

func attached(settled bool) *quorum {
	q := newQuorum()
	q.cluster = &group{MockCluster: raft.NewMockCluster(), q: q, settled: settled}
	return q
}

func TestOnlyASettledLeaderWrites(t *testing.T) {
	require.False(t, attached(false).writes(), "a member that has not settled writes")
	require.True(t, attached(true).writes(), "a settled leader restored from no snapshot does not write")
}

// A member restored from a snapshot writes once its database holds what the
// snapshot's had applied, and not before.
func TestAMemberRestoredFromASnapshotWritesOnlyOnceItHoldsWhatTheSnapshotHad(t *testing.T) {
	ctx := t.Context()
	q := attached(true)
	db, err := replication.Open(ctx, filepath.Join(t.TempDir(), fileName), replication.Leader(q.writes, q.musql))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	_, err = db.ExecContext(ctx, `CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT UNIQUE)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO users VALUES ('u1', 'alice')`)
	require.NoError(t, err)

	mark, err := q.Mark()
	require.NoError(t, err)

	behind := attached(true)
	require.NoError(t, behind.Restored(mark))
	require.False(t, behind.writes(), "a member whose database holds less than its snapshot's writes")

	require.NoError(t, q.Restored(mark))
	require.True(t, q.writes(), "a member holding what its snapshot had does not write")

	require.Error(t, behind.Restored([]byte{0xff}), "a mark that does not decode was taken")
}
