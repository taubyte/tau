package distributed

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/samyfodil/musql/replication"

	sqlsyncv2 "github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v2"
	"github.com/taubyte/tau/pkg/raft"
)

// proposeTimeout is how long a commit waits for its group: musql proposes
// without a deadline.
const proposeTimeout = 10 * time.Second

// quorum is one raft database's side of its group. It is the group's Entries,
// handing every committed entry to musql's Quorum, and it answers musql's
// question at every commit: does this node write?
type quorum struct {
	musql   *replication.Quorum
	cluster raft.Cluster

	// need is what the snapshot this member was restored from had applied. The
	// database holds it only once musql's transport caught up, and writes on
	// nothing less.
	need atomic.Pointer[replication.VersionVector]
}

var _ raft.Entries = (*quorum)(nil)

func newQuorum() *quorum {
	q := &quorum{}
	q.musql = replication.NewQuorum(q.propose)
	return q
}

func (q *quorum) propose(_ context.Context, entry []byte) error {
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
	return q.musql.Apply(ctx, entry)
}

func (q *quorum) Mark() ([]byte, error) {
	frontier := q.musql.Frontier()
	mark := &sqlsyncv2.Frontier{}
	for site, seq := range frontier {
		mark.Vv = append(mark.Vv, &sqlsyncv2.VVEntry{Site: site, Seq: seq})
	}
	return mark.MarshalVT()
}

func (q *quorum) Restored(mark []byte) error {
	var frontier sqlsyncv2.Frontier
	if err := frontier.UnmarshalVT(mark); err != nil {
		return err
	}
	need := make(replication.VersionVector, len(frontier.GetVv()))
	for _, e := range frontier.GetVv() {
		need[e.GetSite()] = e.GetSeq()
	}
	q.need.Store(&need)
	return nil
}
