package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/queue"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

func TestOneStepClaimsRunsAcksAndFinishes(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		h.runs(t, testProject, testEnvironment)
		id := h.planned(t, testRef, testCommit)

		var during plmv1.JobStatus
		h.builder.run = func(_ context.Context, w builderclient.Work, out builderclient.Output) error {
			during = h.status(t, w.JobID)
			fmt.Fprintf(out, "building %s\n", w.CommitSHA)
			return out.Asset(context.Background(), homeID, registry.Limits{}, strings.NewReader("the artifact"))
		}

		if !h.carried(func() { h.ran(t, id) }) {
			require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id), "a run the network lost is run again: %s", h.mustRecord(t, id).Reason)
			return false
		}

		require.Equal(t, plmv1.JobStatus_JobStatusClaimed, during,
			"the record must say Claimed while the run is going")

		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status())
		require.Equal(t, uint32(1), rec.Attempt)
		require.Zero(t, rec.ClaimedUntil)
		require.Empty(t, rec.Holder)

		ready, claimed := depthOf(t, h.work)
		require.Equal(t, 0, ready)
		require.Equal(t, 0, claimed)

		require.Empty(t, h.open(t, testRepo))

		work := h.builder.seen()
		require.Len(t, work, 1)
		require.Equal(t, builderclient.Work{
			JobID: id, RepositoryKey: testRepo, Ref: testRef, CommitSHA: testCommit,
			Before: "", ProjectID: testProject, Attempt: 1, Environment: testEnvironment,
			Within: h.cfg.BuildTimeout, Configures: true,
		}, work[0], "bounded by the build timeout, the lease being that and its margin, and told the repository is the project's configuration")

		job, err := h.job(id)
		require.NoError(t, err)

		// WHAT THE RUN PRODUCED IS ON THE JOB AS CONTENT IDS, and the bytes are in
		// the asset store — one Put for the artifact, during the run, and one for
		// the log, at the end of it.
		require.Equal(t, map[string]string{"prod/" + homeID: assetCID([]byte("the artifact"))}, job.GetAssetCid())
		require.Equal(t, "the artifact", h.assets.content(t, job.GetAssetCid()["prod/"+homeID]))

		logCID, logged := job.GetLogs()[stamp(1)]
		require.True(t, logged, "the log of attempt 1 is keyed by the attempt: %v", job.GetLogs())
		p, err := rpctest.Again(t, func() (manifests.Pointer, error) {
			return h.manifests.Resolve(t.Context(), testProject, testEnvironment)
		})
		require.NoError(t, err)
		require.Equal(t, "building "+testCommit+"\n"+
			fmt.Sprintf("prod published as revision 2 (%s), running %s for 1 resources\n", p.Object, testCommit),
			h.assets.content(t, logCID), "and what it published, said where the run's log ends")

		// And no file is left behind once the builder lets go: the log is scratch, and
		// what survives is the cid above.
		h.letGo(t)
		return true
	})
}

func TestBeforeIsWhatThisServiceItselfLastFinished(t *testing.T) {
	h := newHarness(t)

	first := h.planned(t, testRef, testCommit)
	h.ran(t, first)

	next := "89abcdef0123456789abcdef0123456789abcdef"
	second := h.planned(t, testRef, next)
	h.ran(t, second)

	require.Empty(t, h.handed(t, first).Before, "a ref with no history is a full build")
	require.Equal(t, testCommit, h.handed(t, second).Before)

	// A different ref of the same repository has its own anchor.
	other := h.planned(t, "refs/heads/other", testCommit)
	h.ran(t, other)
	require.Empty(t, h.handed(t, other).Before)
}

func TestARunThatFailsIsTerminalRatherThanRetried(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.builder.run = func(context.Context, builderclient.Work, builderclient.Output) error {
		return errors.New("compile error")
	}

	h.ran(t, id)

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, rec.status())
	require.Contains(t, rec.Reason, "compile error")

	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 0, ready)
	require.Equal(t, 0, claimed)

	// And no anchor: a failed build must not become the commit the next one
	// diffs from.
	require.Empty(t, h.lastCommit(testProject, testRepo, testRef, testEnvironment))
}

func TestABuilderThatPanicsIsAFailedBuild(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.builder.run = func(context.Context, builderclient.Work, builderclient.Output) error { panic("nil map write") }

	h.ran(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, h.status(t, id))
	require.Contains(t, h.mustRecord(t, id).Reason, "panicked")
}

func TestCancelWhileRunningStopsTheRunAndKeepsTheCancelledStatus(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	var ctxErr error
	h.builder.run = func(ctx context.Context, w builderclient.Work, _ builderclient.Output) error {
		require.NoError(t, h.cancel(w.JobID))
		<-ctx.Done()
		ctxErr = ctx.Err()
		return ctx.Err()
	}

	h.ran(t, id)

	require.Equal(t, context.Canceled, ctxErr)
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id),
		"a cancelled job must not be overwritten with the outcome of the run that was cancelled")
	require.Empty(t, h.lastCommit(testProject, testRepo, testRef, testEnvironment))
}

func TestTheRunIsBoundedByWhicheverOfTheLeaseAndThePolicyIsShorter(t *testing.T) {
	t.Run("the lease is the bound", func(t *testing.T) {
		h := newHarnessCfg(t, func(c *Config) {
			c.BuildTimeout = time.Hour
			c.ClaimMargin = time.Minute
		})
		id := h.planned(t, testRef, testCommit)

		var left time.Duration
		h.builder.run = func(ctx context.Context, _ builderclient.Work, _ builderclient.Output) error {
			deadline, ok := ctx.Deadline()
			require.True(t, ok, "a run must always be bounded")
			left = time.Until(deadline)
			return nil
		}
		h.ran(t, id)

		// VisibilityTimeout defaulted to BuildTimeout + DefaultClaimMargin, and
		// the margin here is a minute rather than the default.
		want := h.cfg.Queue.VisibilityTimeout - time.Minute
		require.InDelta(t, want.Seconds(), left.Seconds(), 5)
	})

	t.Run("the policy is the bound", func(t *testing.T) {
		h := newHarnessCfg(t, func(c *Config) {
			c.BuildTimeout = time.Minute
			c.Queue.VisibilityTimeout = 24 * time.Hour
		})
		id := h.planned(t, testRef, testCommit)

		var left time.Duration
		h.builder.run = func(ctx context.Context, _ builderclient.Work, _ builderclient.Output) error {
			deadline, ok := ctx.Deadline()
			require.True(t, ok, "a run must always be bounded")
			left = time.Until(deadline)
			return nil
		}
		h.ran(t, id)
		require.InDelta(t, time.Minute.Seconds(), left.Seconds(), 5,
			"a generous lease must not silently become the build timeout")
	})
}

func TestARunWhoseClaimExpiredMidRunPublishesNothing(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)

		h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
			fmt.Fprint(out, "a build whose claim went\n")
			// Somebody else takes the job while this run is going: the lease
			// elapses and the queue redelivers it.
			h.clock.advance(h.cfg.Queue.VisibilityTimeout + time.Second)
			_, err := h.work.Claim()
			require.NoError(t, err)
			return nil
		}

		var err error
		carried := h.carried(func() { err = h.runNext(t) })

		// A run the network lost decides nothing either.
		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusClaimed, rec.status(),
			"the loser must not write a terminal status")
		require.Empty(t, h.lastCommit(testProject, testRepo, testRef, testEnvironment), "and must not move the anchor")
		require.Zero(t, h.assets.count(),
			"and must ship nothing: an ack it cannot make is a log no record will ever name, "+
				"which is the orphan the shutdown path already declines to create")
		if !carried {
			return false
		}
		require.ErrorIs(t, err, queue.ErrStaleDelivery)
		return true
	})
}

func TestLeadershipLostMidRunPublishesNothing(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)

		h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
			fmt.Fprint(out, "a build whose node stopped leading\n")
			h.store.stepDown()
			return nil
		}

		var err error
		carried := h.carried(func() { err = h.runNext(t) })

		// A run the network lost decides nothing either.
		require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, id))
		require.Empty(t, h.lastCommit(testProject, testRepo, testRef, testEnvironment))
		_, claimed := depthOf(t, h.work)
		require.Equal(t, 1, claimed, "and the delivery a follower could not settle comes back")
		require.Zero(t, h.assets.count(), "and nothing it built or printed reached the store")
		if !carried {
			return false
		}
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
		require.ErrorContains(t, err, "not the leader of "+plmclient.QueueDomain)
		return true
	})
}

func TestAWorkerThatDiedCostsAnAttemptAndTheJobComesBack(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)

		// A dead worker is a claim nobody ever acknowledges.
		d, err := h.work.Claim()
		require.NoError(t, err)
		require.Equal(t, uint32(1), d.Attempt)

		h.clock.advance(h.cfg.Queue.VisibilityTimeout + time.Second)

		if !h.carried(func() { h.ran(t, id) }) {
			require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id), "a run the network lost is run again: %s", h.mustRecord(t, id).Reason)
			return false
		}
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))
		require.Equal(t, uint32(1), h.mustRecord(t, id).Attempt,
			"the record counts the runs it actually saw")

		work := h.builder.seen()
		require.Len(t, work, 1)
		require.Equal(t, uint32(1), work[0].Attempt)
		return true
	})
}

func TestAnExhaustedJobIsDeadLetteredAndTheDrainMarksItFailed(t *testing.T) {
	// New opens the queue from cfg, so setting MaxAttempts before construction is
	// enough.
	h := newHarnessCfg(t, func(c *Config) {
		c.Queue.MaxAttempts = 1
	})
	id := h.planned(t, testRef, testCommit)

	// One delivery nobody acknowledges, then the lease elapses.
	_, err := h.work.Claim()
	require.NoError(t, err)
	h.clock.advance(h.cfg.Queue.VisibilityTimeout + time.Second)

	// The sweep in this cycle buries it; there is nothing left to claim.
	require.False(t, h.mustStep(t))
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id),
		"a buried job's record is still Open until something drains the dead letter")

	dead := h.deadLetter(t)
	ready, _ := depthOf(t, dead)
	require.Equal(t, 1, ready)

	// The next cycle drains it.
	require.True(t, h.mustStep(t))

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, rec.status())
	require.Equal(t, "attempts exhausted", rec.Reason)
	require.Empty(t, h.open(t, testRepo))

	ready, claimed := depthOf(t, dead)
	require.Equal(t, 0, ready)
	require.Equal(t, 0, claimed)
	require.Empty(t, h.builder.seen(), "an exhausted job is never run again")
}

func TestDrainingADeadLetterEntryForAFinishedJobJustAcksIt(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusCancelled, "cancelled"))

	require.NoError(t, h.dead.Push(id, nil))
	require.True(t, h.mustStep(t))

	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
	ready, _ := depthOf(t, h.dead)
	require.Equal(t, 0, ready)
}

func TestAnItemWithNoRecordIsAckedAndDropped(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.work.Push(unknownJobID, nil))

	require.True(t, h.mustStep(t))
	require.Empty(t, h.builder.seen())

	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 0, ready)
	require.Equal(t, 0, claimed)
}

func TestARedeliveredJobThatIsAlreadyFinishedIsDropped(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusSuccess, ""))

	require.True(t, h.mustStep(t))
	require.Empty(t, h.builder.seen())

	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 0, ready)
	require.Equal(t, 0, claimed)
}

func TestOnlyTheLeaderOfTheDomainClaims(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	follower, _, err := h.net.server(t, Config{}, withStore(h.store), withRecords(h.records), withClock(h.clock.now))
	require.NoError(t, err)
	t.Cleanup(func() { follower.Close() })

	h.store.stepDown()

	_, err = follower.step(t.Context())
	require.ErrorIs(t, err, queue.ErrNotLeader)
	_, err = h.step(t.Context())
	require.ErrorIs(t, err, queue.ErrNotLeader)

	require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))
	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 1, ready)
	require.Equal(t, 0, claimed)
}

func TestANodeWithNoBuilderKeepsTheQueueSweptAndClaimsNothing(t *testing.T) {
	s := newHarnessWithoutBuilders(t).server

	jobs, err := rpctest.Again(t, func() ([]*plmv1.QueuedJob, error) {
		return s.enqueue(t.Context(), &plmv1.PushEvent{
			RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit,
		})
	})
	require.NoError(t, err)

	worked, err := s.step(t.Context())
	require.NoError(t, err)
	require.False(t, worked)

	ready, claimed := depthOf(t, s.work)
	require.Equal(t, 1, ready, "the item is left for a node that can run it")
	require.Equal(t, 0, claimed)

	require.Len(t, jobs, 1)
	rec, found, err := s.readRecord(jobs[0].GetId())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, rec.status())
}

func TestStepReportsAStoreThatRefusesTheClaimWrite(t *testing.T) {
	h := newHarness(t)
	h.planned(t, testRef, testCommit)

	// The claimed event is the step's first write to the job's store.
	h.records.failBatches(errors.New("the store is full"))

	err := h.runNext(t)
	require.Error(t, err)
	require.Empty(t, h.builder.seen(), "a job whose claim could not be recorded must not run")
}

func TestStepReportsACorruptEventRatherThanRunningIt(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.records.garble(t, id)

	err := h.runNext(t)
	require.Error(t, err)
	require.Empty(t, h.builder.seen())
}

func TestTheStartedLoopEventuallyRunsAQueuedJob(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarnessCfg(t, func(c *Config) {
			c.ClaimInterval = time.Millisecond
		})
		id := h.planned(t, testRef, testCommit)

		var ran atomic.Bool
		h.builder.run = func(context.Context, builderclient.Work, builderclient.Output) error { ran.Store(true); return nil }

		faults := h.net.faulted()
		require.NoError(t, h.serve(t.Context()))
		// A run the network lost waits for its claim to lapse, on a clock that does not
		// move here: the wait also ends on a fault.
		require.Eventually(t, func() bool {
			return h.status(t, id) == plmv1.JobStatus_JobStatusSuccess || faults != h.net.faulted()
		}, 5*time.Second, time.Millisecond, "the claim loop never ran the job")
		if faults != h.net.faulted() {
			require.Contains(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusClaimed, plmv1.JobStatus_JobStatusSuccess}, h.status(t, id),
				"a run the network lost leaves its job claimed")
			return false
		}
		require.True(t, ran.Load())
		return true
	})
}

func TestStepReportsEachOfTheStoresRefusals(t *testing.T) {
	t.Run("the dead letter cannot be read", func(t *testing.T) {
		h := newHarness(t)
		h.store.failBarrier(errors.New("timed out"))

		_, err := h.step(t.Context())
		require.ErrorContains(t, err, "dead letter claim")
	})

	t.Run("the dead letter cannot be claimed", func(t *testing.T) {
		h := newHarness(t)
		require.NoError(t, h.dead.Push(unknownJobID, nil))
		h.store.failBatches(errors.New("log is full"))

		_, err := h.step(t.Context())
		require.ErrorContains(t, err, "dead letter claim")
	})

	t.Run("the sweep cannot write", func(t *testing.T) {
		h := newHarness(t)
		h.planned(t, testRef, testCommit)

		// An expired claim, so the sweep has something to move.
		_, err := h.work.Claim()
		require.NoError(t, err)
		h.clock.advance(h.cfg.Queue.VisibilityTimeout + time.Second)
		h.store.failBatches(errors.New("log is full"))

		_, err = h.step(t.Context())
		require.ErrorContains(t, err, "sweep")
	})

	t.Run("the claim cannot be written", func(t *testing.T) {
		h := newHarness(t)
		h.planned(t, testRef, testCommit)
		h.store.failBatches(errors.New("log is full"))

		_, err := h.step(t.Context())
		require.ErrorContains(t, err, "claim")
		require.Empty(t, h.builder.seen())
	})
}

func TestSettleReportsARecordItCannotRead(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)

		h.builder.run = func(context.Context, builderclient.Work, builderclient.Output) error {
			h.records.garble(t, id)
			return nil
		}

		var err error
		carried := h.carried(func() { err = h.runNext(t) })

		ready, claimed := depthOf(t, h.work)
		require.Equal(t, 0, ready)
		require.Equal(t, 1, claimed, "a record nothing could read must not cost the item that names it, nor a run the network lost")
		if !carried {
			return false
		}
		require.ErrorContains(t, err, "does not decode")
		return true
	})
}

func TestTheDeadLetterDrainReportsAnAckItCannotMake(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusCancelled, "cancelled"))
	require.NoError(t, h.dead.Push(id, nil))

	// The claim's own entry commits, and the ack's does not.
	h.store.onBatch(func() { h.store.failBatches(errors.New("log is full")) })

	_, err := h.step(t.Context())
	require.ErrorContains(t, err, "dead letter ack")
}

func TestTheDeadLetterDrainReportsARecordItCannotWrite(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	require.NoError(t, h.dead.Push(id, nil))

	h.records.failBatches(errors.New("the store is full"))

	_, err := h.step(t.Context())
	require.ErrorContains(t, err, "finishing job "+id)

	h.records.failBatches(nil)
	ready, claimed := depthOf(t, h.dead)
	require.Equal(t, 0, ready)
	require.Equal(t, 1, claimed, "an entry whose record could not be written stays claimed and comes back")
}

func TestASectionThatCannotBarrierDecidesNothing(t *testing.T) {
	t.Run("the claim's section", func(t *testing.T) {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)

		// The queue's own claim commits; begin's barrier is then refused.
		h.store.onBatch(func() { h.store.failBarrier(errors.New("timed out")) })

		err := h.runNext(t)
		require.ErrorContains(t, err, "barrier on "+plmclient.QueueDomain)
		require.Empty(t, h.builder.seen(), "a job whose section could not barrier must not run")
		require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id),
			"and its record must not have moved")
	})

	t.Run("the settle's section", func(t *testing.T) {
		intact(t, func(t *testing.T) bool {
			h := newHarness(t)
			id := h.planned(t, testRef, testCommit)

			// begin's barrier is taken and the build runs; settle's is refused.
			h.builder.run = func(context.Context, builderclient.Work, builderclient.Output) error {
				h.store.failBarrier(errors.New("timed out"))
				return nil
			}

			var err error
			carried := h.carried(func() { err = h.runNext(t) })

			// A run the network lost decides nothing either.
			h.store.failBarrier(nil)
			require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, id),
				"a section that could not barrier must not decide the outcome of the run")
			require.Empty(t, h.lastCommit(testProject, testRepo, testRef, testEnvironment))
			_, claimed := depthOf(t, h.work)
			require.Equal(t, 1, claimed, "and the delivery it did not ack comes back")
			if !carried {
				return false
			}
			require.ErrorContains(t, err, "barrier on "+plmclient.QueueDomain)
			return true
		})
	})

	t.Run("the dead letter drain's section", func(t *testing.T) {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		require.NoError(t, h.dead.Push(id, nil))

		h.store.onBatch(func() { h.store.failBarrier(errors.New("timed out")) })

		_, err := h.step(t.Context())
		require.ErrorContains(t, err, "barrier on "+plmclient.QueueDomain)

		h.store.failBarrier(nil)
		require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))
		ready, claimed := depthOf(t, h.dead)
		require.Equal(t, 0, ready)
		require.Equal(t, 1, claimed, "the entry stays claimed and comes back")
	})
}

func TestTheDeadLetterDrainReportsACorruptRecord(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	require.NoError(t, h.dead.Push(id, nil))
	h.records.garble(t, id)

	_, err := h.step(t.Context())
	require.ErrorContains(t, err, "does not decode")

	ready, claimed := depthOf(t, h.dead)
	require.Equal(t, 0, ready)
	require.Equal(t, 1, claimed, "and the entry is not acknowledged")
}

// meter records what was accounted for.
type meter struct {
	mu     sync.Mutex
	events []Accounted
}

func (m *meter) Record(_ context.Context, ev Accounted) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev)
}

func (m *meter) of(op Op) []Accounted {
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []Accounted
	for _, ev := range m.events {
		if ev.Op == op {
			out = append(out, ev)
		}
	}
	return out
}

func TestASuccessfulBuildIsAccounted(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		return aSuccessfulBuildIsAccounted(t)
	})
}

func aSuccessfulBuildIsAccounted(t *testing.T) bool {
	m := &meter{}
	h := newHarness(t)
	h.meter = m
	store := h.assets
	h.runs(t, testProject, testEnvironment)
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		fmt.Fprintln(out, "building")
		h.clock.advance(90 * time.Second)
		return out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("the artifact"))
	}
	if !h.carried(func() { h.ran(t, id) }) {
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id), "a run the network lost is run again: %s", h.mustRecord(t, id).Reason)
		return false
	}

	// THE MINUTE, and what kind of minute it was: the plan's, then the build of the
	// one environment it fed.
	builds := m.of(OpBuild)
	require.Len(t, builds, 2)
	require.Empty(t, builds[0].Environment, "a plan builds no environment")
	build := builds[1]
	require.Equal(t, 90*time.Second, build.Duration, "what it occupied a builder for")
	require.True(t, build.Succeeded)
	require.Equal(t, id, build.Job)
	require.Equal(t, testRepo, build.Repository)
	require.NotEmpty(t, build.Project, "with the tenant on it")
	require.Equal(t, testEnvironment, build.Environment, "a run builds one environment")

	// THE BYTES, separately for the artifact and the log, because they have
	// different lifetimes and, in every pricing model that exists, different
	// prices.
	artifacts := m.of(OpArtifact)
	require.Len(t, artifacts, 1)
	require.Equal(t, uint64(len("the artifact")), artifacts[0].Bytes)
	require.Equal(t, "prod", artifacts[0].Environment, "and what it produced IS per-deployment")

	logs := m.of(OpLog)
	require.Len(t, logs, 1)
	require.Equal(t, logBytes(t, store.events(t, h.mustRecord(t, id).Logs[stamp(1)])), logs[0].Bytes,
		"a log's bytes are its records'")
	return true
}

func TestAFailedBuildIsAccounted(t *testing.T) {
	m := &meter{}
	h := newHarness(t)
	h.meter = m
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(context.Context, builderclient.Work, builderclient.Output) error {
		h.clock.advance(30 * time.Second)
		return errors.New("the toolchain fell over")
	}
	h.ran(t, id)

	builds := m.of(OpBuild)
	require.Len(t, builds, 2, "the plan's and the build's")
	require.Equal(t, 30*time.Second, builds[1].Duration)
	require.False(t, builds[1].Succeeded)
}

func TestNoMeterIsTheOrdinaryCase(t *testing.T) {
	h := newHarness(t)
	h.runs(t, testProject, testEnvironment)
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		return out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("the artifact"))
	}
	h.ran(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))
}

// A JOB WHOSE EVENTS NEVER REACH THIS BUILDER: the claim came through raft and the
// job through kvdb. It is read RecordReads times, then failed by name, its item
// acked, so a user can find it and retry it.
func TestAClaimedJobWhoseEventsNeverArriveIsFailedAfterItsReads(t *testing.T) {
	h := newHarnessCfg(t, func(c *Config) {
		c.RecordReads = 3
		c.RecordReadInterval = time.Millisecond
	})
	require.NoError(t, h.work.Push(unknownJobID, nil))
	require.True(t, h.mustStep(t))

	rec := h.mustRecord(t, unknownJobID)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, rec.status())
	require.Equal(t, orphanReason(3), rec.Reason)
	require.Contains(t, rec.Reason, "retry it")
	require.Len(t, h.terminal(t, unknownJobID), 1, "a failure the retention pass can find")
	require.Empty(t, h.builder.seen(), "and nothing was built")

	ready, claimed := depthOf(t, h.work)
	require.Zero(t, ready+claimed, "the item is acked, so it is not claimed forever")

	// AND IT IS RETRIED like any failed job: a retry reopens it, for when its
	// events do arrive.
	require.NoError(t, h.retry(unknownJobID))
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, unknownJobID))
}

// AND ONE WHOSE EVENTS ARRIVE BETWEEN READS is built: the wait is for the lag, not
// a refusal of it.
func TestAClaimedJobWhoseEventsArriveLateIsBuilt(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarnessCfg(t, func(c *Config) {
			c.RecordReads = 3
			c.RecordReadInterval = time.Millisecond
		})
		id := h.planned(t, testRef, testCommit)
		rec := h.mustRecord(t, id)
		h.records.erase(t, id)

		h.records.onList(eventPrefix(id), func() { h.plantRecord(t, rec) })
		carried := h.carried(func() { h.ran(t, id) })

		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id), "and a run the network lost is run again")
		if !carried {
			return false
		}
		require.Len(t, h.builder.seen(), 1)
		return true
	})
}

func TestAClaimedJobsWaitEndsWithTheRun(t *testing.T) {
	h := newHarnessCfg(t, func(c *Config) {
		c.RecordReads = 1000
		c.RecordReadInterval = time.Hour
	})
	require.NoError(t, h.work.Push(unknownJobID, nil))
	d, err := h.work.Claim()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	h.records.onList(eventPrefix(unknownJobID), cancel)
	require.ErrorIs(t, h.run(ctx, d, h.builderID, h.onBuilder), context.Canceled)

	_, found, err := h.readRecord(unknownJobID)
	require.NoError(t, err)
	require.False(t, found, "a wait that ended decided nothing")
}

// logBytes is how long a log of these events is.
func logBytes(t testing.TB, evs []*plmv1.Job_Event) uint64 {
	t.Helper()
	var log bytes.Buffer
	for _, ev := range evs {
		written := proto.Clone(ev).(*plmv1.Job_Event)
		written.Offset = 0
		require.NoError(t, builderclient.WriteLog(&log, written))
	}
	return uint64(log.Len())
}
