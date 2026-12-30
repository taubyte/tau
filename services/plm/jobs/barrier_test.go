package jobs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
)

// The barrier budget, asserted: a Barrier is a replicated raft log entry, the
// claim loop runs forever, and reconcile walks every open job.

// spent runs f and reports how many barriers it took.
func spent(h *harness, f func()) int64 {
	before := h.store.barriers.Load()
	f()
	return h.store.barriers.Load() - before
}

func TestWhatTheSectionsBarriersCost(t *testing.T) {
	// An idle cycle is the floor, paid once per ClaimInterval.
	t.Run("an idle claim cycle", func(t *testing.T) {
		h := newHarness(t)
		n := spent(h, func() {
			worked, err := h.step(t.Context())
			require.NoError(t, err)
			require.False(t, worked)
		})
		t.Logf("barriers=%d", n)
		require.Equal(t, int64(3), n,
			"the dead letter's claim, the sweep, and the work queue's claim — all pkg/queue's own")
	})

	// A claimed, built and settled job costs five more: begin's lead(), then settle's
	// four (the ack's section, the ack, the record's section, and the section filing
	// its log). The log handoff to the asset store sits between the last two, outside
	// jobLock, after the record, so the log ends with what the run left the job as.
	t.Run("a cycle that claims, runs and settles a job", func(t *testing.T) {
		intact(t, func(t *testing.T) bool {
			h := newHarness(t)
			id := h.planned(t, testRef, testCommit)

			var carried bool
			n := spent(h, func() { carried = h.carried(func() { require.True(t, h.mustStep(t)) }) })
			t.Logf("barriers=%d", n)
			if !carried {
				require.Contains(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusSuccess, plmv1.JobStatus_JobStatusClaimed}, h.status(t, id),
					"a run the network lost leaves its job claimed")
				return false
			}
			require.Equal(t, int64(8), n,
				"the three above, plus begin's lead(), settle's three lead()s and settle's ack")
			require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))
			return true
		})
	})

	// The dead-letter drain's own section costs one more, on a path that only
	// runs when a job has spent every delivery it had.
	t.Run("a dead-letter drain", func(t *testing.T) {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		exhaust(t, h)

		n := spent(h, func() {
			drained, err := h.drainDeadLetter()
			require.NoError(t, err)
			require.True(t, drained)
		})
		t.Logf("barriers=%d", n)
		require.Equal(t, int64(3), n, "the claim, the section's lead(), and the ack")
		require.Equal(t, plmv1.JobStatus_JobStatusFailed, h.status(t, id))
	})

	// Why mend's barrier is on the delete branch: a pass over live jobs is one barrier
	// for the whole walk, not one per open job.
	t.Run("a reconcile pass over open jobs", func(t *testing.T) {
		h := newHarness(t)
		const open = 16
		for i := range open {
			h.push(t, testRef, shaOf(i))
		}
		require.Len(t, h.open(t, testRepo), open)

		n := spent(h, func() { require.NoError(t, h.reconcile()) })
		t.Logf("openJobs=%d barriers=%d", open, n)
		require.Equal(t, int64(1), n,
			"one for the pass. A barrier per row would be %d, every ReconcileEvery, forever", open)
	})

	// The age gate is what keeps that true once the jobs are old enough to be
	// re-queued: past the cutoff every row costs a push, and a push barriers.
	t.Run("a reconcile pass that actually repairs", func(t *testing.T) {
		h := newHarness(t)
		const open = 4
		for i := range open {
			id := h.push(t, testRef, shaOf(i))
			// A record with no item is what reconcile repairs. Draining the
			// item without acking the record is how one is made.
			d, err := h.work.Claim()
			require.NoError(t, err)
			require.NoError(t, h.work.Ack(d))
			require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))
		}
		h.clock.advance(h.cfg.Queue.VisibilityTimeout + h.cfg.BuildTimeout + time.Minute)

		n := spent(h, func() { require.NoError(t, h.reconcile()) })
		ready, _ := depthOf(t, h.work)
		t.Logf("openJobs=%d repaired=%d barriers=%d", open, ready, n)
		require.Equal(t, open, ready)
		require.Equal(t, int64(1+open), n, "one for the pass, and one per push it made")
	})

	// Withdrawing the items of jobs that ended lately costs the queue's Remove its own
	// barrier per such job, and nothing while the queue holds nothing waiting.
	t.Run("a reconcile pass over jobs that ended lately", func(t *testing.T) {
		h := newHarness(t)
		const ended = 4
		for i := range ended {
			id := h.push(t, testRef, shaOf(i))
			require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusCancelled, "cancelled"))
		}

		n := spent(h, func() { require.NoError(t, h.reconcile()) })
		t.Logf("ended=%d barriers=%d", ended, n)
		requireNoWork(t, h)
		require.Equal(t, int64(1+ended), n, "one for the pass, and one per withdrawal")

		n = spent(h, func() { require.NoError(t, h.reconcile()) })
		require.Equal(t, int64(1), n, "and none once nothing waits")
	})

	// The delete branch costs nothing more: the rows say which decision wrote them,
	// so dropping one needs no barrier.
	t.Run("a reconcile pass over orphaned rows", func(t *testing.T) {
		h := newHarness(t)
		const orphans = 4
		for i := range orphans {
			h.plant(t, testRepo, jobIDOf(t, shaOf(i)))
		}
		require.Len(t, h.open(t, testRepo), orphans)

		n := spent(h, func() { require.NoError(t, h.reconcile()) })
		t.Logf("orphans=%d barriers=%d", orphans, n)
		require.Empty(t, h.open(t, testRepo))
		require.Equal(t, int64(1), n, "one for the pass, however many rows it dropped")
	})
}

// jobIDOf is the id a push of this commit would mint, for a test that needs a
// well-formed id without a record behind it.
func jobIDOf(t *testing.T, commit string) string {
	t.Helper()
	key, ok := parseRepositoryKey(testRepo)
	require.True(t, ok)
	return jobID(testProject, key, testRef, commit)
}

// shaOf is a distinct full object name per index, so each push is a different
// job rather than the same one deduplicated.
func shaOf(i int) string {
	return testCommit[:len(testCommit)-2] + string("0123456789abcdef"[i/16]) + string("0123456789abcdef"[i%16])
}

// A HELD FOLLOW COSTS NO BARRIER WHILE IT WAITS: it reads the record from this
// node's replica each RecordReadInterval, which takes none, however long it waits.
func TestAHeldFollowTakesNoBarrierWhileItWaits(t *testing.T) {
	cost := func(wait time.Duration) int64 {
		h := newHarnessCfg(t, func(c *Config) { c.RecordReadInterval = time.Millisecond })
		id := h.planned(t, testRef, testCommit)
		return spent(h, func() {
			var out collector
			following := make(chan error, 1)
			go func() {
				following <- h.follow(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1}, out.send)
			}()
			out.waitStatus(plmv1.JobStatus_JobStatusOpen, nil)
			time.Sleep(wait)
			require.NoError(t, h.cancel(id))
			<-following
		})
	}
	quiet, long := cost(0), cost(50*time.Millisecond)
	t.Logf("barriers quiet=%d long=%d", quiet, long)
	require.Equal(t, quiet, long)
}
