package jobs

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/queue"
)

// One test per pair of transitions that can be in flight at once: each reads the
// job, decides, and appends, and nothing in the store sees that the second decided
// on a stale read.
//
// Each race runs in every order of its schedule's points (schedule_test.go), but
// reconcile's, whose first racer is another node: it takes no lock here, so it
// lands inside mend's section, at a gate.

// window is how long a gate holds a transition after its read: long enough for
// an unsynchronised sibling to read AND write, so that a lost update is
// reproduced rather than merely made likely.
const window = 100 * time.Millisecond

// readGate fires a hook after a watched read answers: a key of the queue's raft
// store, or a prefix of the job records listed. It counts reads because a
// section that triages on one read and decides on a second is only raced at the
// second; it holds several arms for passes over several rows.
type readGate struct {
	mu   sync.Mutex
	arms []*gateArm
}

// gateArm is one armed hook: which reads it watches, which of them it fires on,
// and how many it has seen.
type gateArm struct {
	match func(string) bool
	after int
	seen  int
	hook  func()
}

// watchedStore is the queue's raft store, each read told to a watcher.
type watchedStore struct {
	*fakeStore
	watcher
}

// gatedHarness puts the gate under the queue too, since New opens the queue over
// the store it was given.
func gatedHarness(t *testing.T, opts ...option) (*harness, *readGate) {
	t.Helper()
	store := newStore()
	g := &readGate{}
	h := newHarnessOver(t, watchedStore{fakeStore: store, watcher: g}, store, opts...)
	h.records.gated(g)
	return h, g
}

// onRead arms the gate on the nth read of one key. It is what a section with a
// triage read needs: the read the writes are decided on is the LAST one, and a
// racer released at the first is racing nothing.
func (g *readGate) onRead(t *testing.T, key string, nth int, racer func()) <-chan struct{} {
	t.Helper()
	return g.arm(func(k string) bool { return k == key }, nth, racer)
}

func (g *readGate) arm(match func(string) bool, after int, racer func()) <-chan struct{} {
	done := make(chan struct{})
	g.mu.Lock()
	defer g.mu.Unlock()
	g.arms = append(g.arms, &gateArm{match: match, after: after, hook: func() {
		go func() {
			defer close(done)
			racer()
		}()
		time.Sleep(window)
	}})
	return done
}

// wrote is a delta applied, which no gate watches.
func (g *readGate) wrote([]string) {}

// read is a read answered.
func (g *readGate) read(key string) {
	g.mu.Lock()
	var hook func()
	for i, a := range g.arms {
		if !a.match(key) {
			continue
		}
		if a.seen++; a.seen == a.after {
			hook = a.hook
			g.arms = append(g.arms[:i], g.arms[i+1:]...)
		}
		break
	}
	g.mu.Unlock()

	if hook != nil {
		hook()
	}
}

func (s watchedStore) Get(key string) ([]byte, bool) {
	value, found := s.fakeStore.Get(key)
	s.read(key)
	return value, found
}

// requireCancelKept asserts a cancel that answered the caller is the record's last
// word; a refusal (the job had finished) is the only other honest answer.
func requireCancelKept(t *testing.T, h *harness, id string, err error) {
	t.Helper()
	t.Logf("cancel=%v status=%s anchor=%q builds=%d",
		err, h.status(t, id), h.lastCommit(testProject, testRepo, testRef, testEnvironment), len(h.builder.seen()))
	if err != nil {
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err),
			"the only honest refusal is a job that had already finished")
		rec := h.mustRecord(t, id)
		require.True(t, rec.terminal(), "and then it really must have finished")
		require.NotEqual(t, plmv1.JobStatus_JobStatusCancelled, rec.status(),
			"a refusal means something else finished it")
		return
	}
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id),
		"a cancel that answered nil must not be overwritten")
	require.Empty(t, h.lastCommit(testProject, testRepo, testRef, testEnvironment),
		"and a cancelled plm must not advance the ref anchor")
}

// requireNoWork asserts the job holds no item: a cancelled job's must be gone, and
// a finished one's was acked.
func requireNoWork(t *testing.T, h *harness) {
	t.Helper()
	ready, claimed := depthOf(t, h.work)
	require.Zero(t, ready+claimed, "a job that has ended must not be left with work in the queue")
}

// The claim is the queue's, then the run's: the section that claims the job and
// registers the run's cancel, the build at its builder, the settle. Two pairs of
// sections run as one. A cancel's read of the claim and its decision, when the
// job is unclaimed: one that finds it claimed by the time it decides writes
// nothing and reads again, which is the cancel beginning after the claim, an
// order run here. And the settle's ack and its record: a cancel between them reads
// the job still claimed, as the ack leaves it, and its builder refuses it, the
// run having ended.
func TestACancelIsNotLostToTheClaimThatOverlapsIt(t *testing.T) {
	ended := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		s.over(h)

		var ranErr, cancelErr error
		s.start("claim", func(ctx context.Context) {
			d, err := h.work.Claim()
			if errors.Is(err, queue.ErrNoItem) {
				return
			}
			if err != nil {
				ranErr = err
				return
			}
			s.wait("claim runs")
			ranErr = h.run(ctx, d, h.builderID, s.builder(h.onBuilder))
		})
		s.start("cancel", func(ctx context.Context) { cancelErr = h.server.cancel(ctx, id) })
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, ranErr, errTurnedAway)
			requireCancelUnderFaults(t, h, s, id, cancelErr)
			return
		}
		requireCancelOutcome(t, h, s, id, cancelErr)
		switch {
		case ranErr != nil:
			// A RUN ITS BUILDER TURNED AWAY, because the cancel reached the builder
			// first, was cancelled before it began: its delivery is acked then, with
			// no claim to wait out, and its job cancelled by whichever of the run and
			// the cancel wrote first. Each writes in the section that follows the
			// builder's answer to it.
			require.ErrorIs(t, ranErr, errTurnedAway)
			require.NoError(t, cancelErr)
			require.Empty(t, s.built(), "only a run that never began is turned away")
			require.Empty(t, h.builder.seen(), "a turned-away run builds nothing")
			if s.before(t, "claim builds", "cancel is answered for attempt 1") {
				ended["turned away, then cancelled by the run"]++
			} else {
				ended["turned away, already cancelled"]++
			}
		case cancelErr != nil:
			ended["refused"]++
		case s.built() == buildStopped:
			ended["stopped"]++
		default:
			ended["dropped"]++
		}
		requireNoWork(t, h)
	})
	t.Logf("%d orders: %v", orders, ended)
	ended.require(t, "turned away, already cancelled", "turned away, then cancelled by the run", "refused", "stopped", "dropped")
}

func TestACancelIsNotLostToTheSettleThatOverlapsIt(t *testing.T) {
	ended := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)

		// The state settle runs in: the job Claimed by this node, the delivery still
		// held, the build finished cleanly.
		d, err := h.work.Claim()
		require.NoError(t, err)
		claim := h.mustRecord(t, id)
		claim.Status = int32(plmv1.JobStatus_JobStatusClaimed)
		claim.Attempt = 1
		h.plantRecord(t, claim)
		ran := ranOnTheBuilder(t, h, id, 1, "built\n")
		s.over(h)

		var settleErr, cancelErr error
		s.start("settle", func(ctx context.Context) {
			settleErr = h.settle(ctx, d, s.builder(h.onBuilder), ran, produced{attempt: 1}, nil)
		})
		s.start("cancel", func(ctx context.Context) { cancelErr = h.server.cancel(ctx, id) })
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, settleErr)
			requireCancelUnderFaults(t, h, s, id, cancelErr)
			return
		}
		require.NoError(t, settleErr)
		requireCancelKept(t, h, id, cancelErr)
		requireNoWork(t, h)
		ended[keptOrRefused(cancelErr)]++
	})
	t.Logf("%d orders: %v", orders, ended)
	ended.require(t, "kept", "refused")
}

func keptOrRefused(cancelErr error) string {
	if cancelErr != nil {
		return "refused"
	}
	return "kept"
}

func TestACancelIsNotLostToTheDeadLetterDrainThatOverlapsIt(t *testing.T) {
	ended := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		exhaust(t, h)
		s.over(h)

		var drained bool
		var drainErr, cancelErr error
		s.start("drain", func(context.Context) { drained, drainErr = h.drainDeadLetter() })
		s.start("cancel", func(ctx context.Context) { cancelErr = h.server.cancel(ctx, id) })
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, drainErr)
			requireCancelUnderFaults(t, h, s, id, cancelErr)
			return
		}
		require.NoError(t, drainErr)
		require.True(t, drained)
		requireCancelKept(t, h, id, cancelErr)
		dead, _ := depthOf(t, h.deadLetter(t))
		require.Zero(t, dead, "the drain acks what it drained")
		ended[keptOrRefused(cancelErr)]++
	})
	t.Logf("%d orders: %v", orders, ended)
	ended.require(t, "kept", "refused")
}

// exhaust spends every delivery attempt the queue allows, so the item ends up
// in the dead letter with nobody holding it.
func exhaust(t *testing.T, h *harness) {
	t.Helper()
	for range h.cfg.Queue.MaxAttempts + 1 {
		if _, err := h.work.Claim(); err != nil {
			break
		}
		h.clock.advance(2 * h.cfg.Queue.VisibilityTimeout)
		require.NoError(t, h.work.Sweep())
	}
	ready, claimed := depthOf(t, h.work)
	require.Zero(t, ready+claimed, "the work queue must be empty")
	dead, _ := depthOf(t, h.deadLetter(t))
	require.Equal(t, 1, dead, "the job must be in the dead letter or this test means nothing")
}

func TestAReopenIsNotLostToTheReconcileThatOverlapsIt(t *testing.T) {
	h, gate := gatedHarness(t)

	raced := finishedAndStillListed(t, h, testCommit)
	ahead := finishedAndStillListed(t, h, shaOf(3))

	// Another node's reopen, landing the instant mend's read of the job has
	// answered: its event and its open row, one delta.
	var plantErr error
	planted := gate.onRead(t, eventPrefix(ahead), 1, func() {
		h.elsewhere(t, ahead, &plmv1.JobEvent{Kind: &plmv1.JobEvent_Retried{Retried: &plmv1.JobRetried{}}},
			func(at int64, writer string) string { return openRow(testRepo, ahead, at, writer) })
		plantErr = h.work.Push(ahead, nil)
	})

	// And this node's reopen, released at the read the drop is decided on: the
	// section holds the job's lock, so the retry waits for mend and then reopens.
	var retryErr error
	retried := gate.onRead(t, eventPrefix(raced), 1, func() { retryErr = h.retry(raced) })

	require.NoError(t, h.reconcile())
	<-planted
	<-retried
	require.NoError(t, plantErr)
	require.NoError(t, retryErr, "the caller was told its retry was accepted")

	ready, _ := depthOf(t, h.work)
	t.Logf("raced=%s ahead=%s open=%v ready=%d",
		h.status(t, raced), h.status(t, ahead), h.open(t, testRepo), ready)

	require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, raced))
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, ahead))
	require.ElementsMatch(t, []string{raced, ahead}, h.open(t, testRepo),
		"a reopened job must have an open row, or nothing will ever look at it again")
	require.Equal(t, 2, ready, "and each must have an item")
}

// finishedAndStillListed is a job that has finished with an open row left behind,
// the row mend exists to drop.
// Its item is drained first, so the reopen's push is a real one.
func finishedAndStillListed(t *testing.T, h *harness, commit string) string {
	t.Helper()

	id := h.planned(t, testRef, commit)
	d, err := h.work.Claim()
	require.NoError(t, err)
	require.NoError(t, h.work.Ack(d))
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusFailed, "boom"))
	h.plant(t, testRepo, id)
	return id
}

func TestAWithdrawnItemIsNotPutBackByTheDeliveryThatOverlapsIt(t *testing.T) {
	first := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		// THE PUSH'S OWN JOB, the plan, since a second delivery of the push is what
		// overlaps the cancel.
		h := newHarness(t)
		id := h.push(t, testRef, testCommit)
		s.over(h)

		var deliveryErr, cancelErr error
		s.start("delivery", func(ctx context.Context) {
			_, deliveryErr = h.enqueue(ctx, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
		})
		s.start("cancel", func(ctx context.Context) { cancelErr = h.server.cancel(ctx, id) })
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, deliveryErr)
			requireCancelUnderFaults(t, h, s, id, cancelErr)
			if cancelErr == nil {
				requireNoWork(t, h)
			}
			return
		}
		require.NoError(t, deliveryErr)
		require.NoError(t, cancelErr)
		require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
		requireNoWork(t, h)
		first[s.order[0]]++
	})
	t.Logf("%d orders: %v", orders, first)
	first.require(t, "cancel begins", "delivery begins")
}

func TestANewJobIsNotLeftWithAnItemByTheCancelThatOverlapsItsCreation(t *testing.T) {
	ended := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		h := newHarness(t)
		key, ok := parseRepositoryKey(testRepo)
		require.True(t, ok)
		id := jobID(testProject, key, testRef, testCommit)
		s.over(h)

		var pushed string
		var pushErr, cancelErr error
		s.start("push", func(ctx context.Context) {
			pushed, pushErr = h.enqueueOne(ctx, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
		})
		s.start("cancel", func(ctx context.Context) { cancelErr = h.server.cancel(ctx, id) })
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, pushErr)
			if pushErr == nil {
				require.Equal(t, id, pushed)
			}
			if connect.CodeOf(cancelErr) != connect.CodeNotFound {
				requireCancelUnderFaults(t, h, s, id, cancelErr)
			}
			if cancelErr == nil {
				requireNoWork(t, h)
			}
			return
		}
		require.NoError(t, pushErr)
		require.Equal(t, id, pushed)
		if connect.CodeOf(cancelErr) == connect.CodeNotFound {
			// A cancel that came before the job did changed nothing, and said so.
			require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))
			ready, _ := depthOf(t, h.work)
			require.Equal(t, 1, ready, "and the job it did not find is queued")
			ended["not found"]++
			return
		}
		require.NoError(t, cancelErr)
		require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
		requireNoWork(t, h)
		ended["kept"]++
	})
	t.Logf("%d orders: %v", orders, ended)
	ended.require(t, "not found", "kept")
}
