package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/queue"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// A queue item whose job has ended is settled at once, by whichever node acts
// first. Settling is a deletion the queue makes from its own state: an Ack only
// under the claim's token, a Remove only of an item nobody holds. So a second
// node's settle of the same item finds it gone or claimed and deletes nothing, and
// what it would decide is what the item's next delivery decides anyway (begin
// acks a job that has ended).

// endedWithItsItem is a job cancelled whose item still waits: the cancel's record
// landed, and its node went before the withdrawal did.
func endedWithItsItem(t *testing.T, h *harness) string {
	t.Helper()
	id := h.planned(t, testRef, testCommit)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusCancelled, "cancelled"))
	ready, _ := depthOf(t, h.work)
	require.Equal(t, 1, ready, "the job's item must still wait, or this test means nothing")
	return id
}

// requireSettledCancelled is a cancelled job with nothing left of it in the queue and
// nothing built.
func requireSettledCancelled(t *testing.T, h *harness, id string) {
	t.Helper()
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
	requireNoWork(t, h)
	require.Empty(t, h.builder.seen(), "an ended job is never built")
}

// Both nodes lead for the moment leadership moves, and each runs its pass: the item
// is withdrawn by the first to reach it, and the other's withdrawal is no error.
func TestTwoNodesWithdrawAnEndedJobsItemOnce(t *testing.T) {
	ended := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		h := newHarness(t)
		id := endedWithItsItem(t, h)
		s.over(h)
		b := s.another(t, h, "B")

		var aErr, bErr error
		s.start("A reconciles", func(context.Context) { aErr = h.reconcile() })
		s.start("B reconciles", func(context.Context) { bErr = b.reconcile() })
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, aErr)
			requireAnswered(t, bErr)
			return
		}
		require.NoError(t, aErr)
		require.NoError(t, bErr)
		requireSettledCancelled(t, h, id)
		if s.before(t, "read "+terminalRows(), "B reads "+terminalRows()) {
			ended["A withdrew"]++
		} else {
			ended["B withdrew"]++
		}
	})
	t.Logf("%d orders: %v", orders, ended)
	ended.require(t, "A withdrew", "B withdrew")
}

// A pass and the item's redelivery on another node: one withdraws it before it is
// claimed, or the claim takes it and begin acks it, and the withdrawal finds it
// claimed or gone.
func TestAnEndedJobsItemIsSettledOnceByAPassAndARedelivery(t *testing.T) {
	ended := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		h := newHarness(t)
		id := endedWithItsItem(t, h)
		s.over(h)
		b := s.another(t, h, "B")

		var passErr, ranErr error
		var delivered bool
		s.start("A reconciles", func(context.Context) { passErr = h.reconcile() })
		s.start("B delivers", func(ctx context.Context) {
			d, err := b.work.Claim()
			if errors.Is(err, queue.ErrNoItem) {
				return
			}
			if err != nil {
				ranErr = err
				return
			}
			delivered = true
			ranErr = b.run(ctx, d, h.builderID, s.builder(h.onBuilder))
		})
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, passErr)
			requireAnswered(t, ranErr)
			return
		}
		require.NoError(t, passErr)
		require.NoError(t, ranErr)
		requireSettledCancelled(t, h, id)
		if delivered {
			ended["dropped at the claim"]++
		} else {
			ended["withdrawn"]++
		}
	})
	t.Logf("%d orders: %v", orders, ended)
	ended.require(t, "dropped at the claim", "withdrawn")
}

// A reopening racing a pass keeps its item: the retry finds the item withdrawn and
// pushes its own, or pushes onto the item there and the pass reads the job open.
func TestAReopenRacingAPassKeepsItsItem(t *testing.T) {
	ended := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		h := newHarness(t)
		id := endedWithItsItem(t, h)
		s.over(h)
		b := s.another(t, h, "B")

		var retryErr, passErr error
		s.start("A retries", func(context.Context) { retryErr = h.retry(id) })
		s.start("B reconciles", func(context.Context) { passErr = b.reconcile() })
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, retryErr)
			requireAnswered(t, passErr)
			if retryErr == nil {
				require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))
				ready, claimed := depthOf(t, h.work)
				require.Equal(t, 1, ready+claimed, "a job a caller was told is queued must have an item")
			}
			return
		}
		require.NoError(t, retryErr)
		require.NoError(t, passErr)
		require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))
		ready, claimed := depthOf(t, h.work)
		require.Equal(t, 1, ready+claimed, "a job a caller was told is queued must have an item")
		require.Equal(t, []string{id}, h.open(t, testRepo))
		if s.before(t, "B reads "+terminalRows(), "A retries begins") {
			ended["withdrawn, then reopened"]++
		} else {
			ended["reopened, then read open"]++
		}
	})
	t.Logf("%d orders: %v", orders, ended)
	ended.require(t, "withdrawn, then reopened", "reopened, then read open")
}

// The node whose run was turned away settles its delivery, and another node's pass
// beside it cannot: an item claimed is its holder's.
func TestATurnedAwayRunsDeliveryIsSettledOnceBesideAPass(t *testing.T) {
	ended := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		d := claimedAndCancelled(t, h, id)
		s.over(h)
		b := s.another(t, h, "B")

		var settleErr, passErr error
		s.start("A settles", func(context.Context) { settleErr = h.turnedAway(d) })
		s.start("B reconciles", func(context.Context) { passErr = b.reconcile() })
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, settleErr)
			requireAnswered(t, passErr)
			return
		}
		require.NoError(t, settleErr)
		require.NoError(t, passErr)
		requireSettledCancelled(t, h, id)
		ended[s.order[0]]++
	})
	t.Logf("%d orders: %v", orders, ended)
	ended.require(t, "A settles begins", "B reconciles begins")
}

// claimedAndCancelled is id's delivery, claimed by a run at attempt 1 that a cancel
// then ended: the cancel's withdrawal was refused, the item being claimed.
func claimedAndCancelled(t *testing.T, h *harness, id string) queue.Delivery {
	t.Helper()
	d, err := h.work.Claim()
	require.NoError(t, err)
	claim := h.mustRecord(t, id)
	claim.Status, claim.Attempt = int32(plmv1.JobStatus_JobStatusClaimed), 1
	h.plantRecord(t, claim)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusCancelled, "cancelled"))
	return d
}

// A RUN ITS BUILDER TURNS AWAY before its job's record says cancelled cancels the job
// itself, and settles its delivery with it; the cancel that follows finds it done.
func TestARunTurnedAwayCancelsItsJobAndSettlesAtOnce(t *testing.T) {
	for name, push := range map[string]func(*testing.T, *harness) string{
		"a build": func(t *testing.T, h *harness) string { return h.planned(t, testRef, testCommit) },
		"a plan":  func(t *testing.T, h *harness) string { return h.push(t, testRef, testCommit) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := push(t, h)
			require.NoError(t, h.onBuilder.Cancel(t.Context(), &builderv1.Run{JobId: id, Attempt: 1}),
				"the cancel reaches the builder before the run does")

			err := h.runNext(t)
			require.ErrorIs(t, err, errTurnedAway)
			requireSettledCancelled(t, h, id)
			require.NoError(t, h.cancel(id), "a cancel of a cancelled job succeeds")
		})
	}
}

// A turned-away run of a job reopened since gives its item back, and one of a job
// gone is acked and nothing more.
func TestATurnedAwayRunLeavesAReopenedJobItsItem(t *testing.T) {
	t.Run("reopened", func(t *testing.T) {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		d := claimedAndCancelled(t, h, id)
		require.NoError(t, h.retry(id), "the push lands on the claimed item, which dedups it")
		ready, claimed := depthOf(t, h.work)
		require.Equal(t, []int{0, 1}, []int{ready, claimed})

		require.NoError(t, h.turnedAway(d))
		ready, claimed = depthOf(t, h.work)
		require.Equal(t, []int{1, 0}, []int{ready, claimed}, "the reopened job is queued at once")
		require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))
	})

	t.Run("gone", func(t *testing.T) {
		h := newHarness(t)
		require.NoError(t, h.work.Push(unknownJobID, nil))
		d, err := h.work.Claim()
		require.NoError(t, err)
		require.NoError(t, h.turnedAway(d))
		requireNoWork(t, h)
	})
}

// A turned-away run whose claim lapsed and went to another run decides nothing: the
// ack comes first, and it is refused.
func TestATurnedAwayRunWithALapsedClaimDecidesNothing(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	stale, err := h.work.Claim()
	require.NoError(t, err)
	claim := h.mustRecord(t, id)
	claim.Status, claim.Attempt = int32(plmv1.JobStatus_JobStatusClaimed), 1
	h.plantRecord(t, claim)
	h.clock.advance(2 * h.cfg.Queue.VisibilityTimeout)
	require.NoError(t, h.work.Sweep())
	h.clock.advance(2 * h.cfg.Queue.VisibilityTimeout)
	live, err := h.work.Claim()
	require.NoError(t, err)

	require.ErrorIs(t, h.turnedAway(stale), queue.ErrStaleDelivery)
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, id), "a stale delivery cancels nothing")
	require.NoError(t, h.work.Ack(live), "and the live one is untouched")
}

// cancelledWhileGone is a builder that goes away mid-build while the job is cancelled.
type cancelledWhileGone struct {
	builderclient.Builder
	h *harness
	t *testing.T
}

func (b cancelledWhileGone) Build(_ context.Context, w builderclient.Work) (*builderv1.Built, error) {
	require.NoError(b.t, b.h.finishNow(b.t, w.JobID, plmv1.JobStatus_JobStatusCancelled, "cancelled"))
	return nil, errors.New("the builder went away")
}

// AN ABANDONED RUN OF A JOB THAT HAS ENDED is acked at once; one of a job still
// claimed by it waits out its lease, the queue's retry.
func TestAnAbandonedRunOfAnEndedJobIsSettledAtOnce(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	d, err := h.work.Claim()
	require.NoError(t, err)

	err = h.run(t.Context(), d, h.builderID, cancelledWhileGone{Builder: h.onBuilder, h: h, t: t})
	require.ErrorIs(t, err, errBuilderLost)
	requireSettledCancelled(t, h, id)
}

// unreachable is the builders of a node that can reach none of them.
type unreachable struct{ Builders }

func (unreachable) At(peer.ID) (builderclient.Builder, error) {
	return nil, errors.New("the builder is out of reach")
}

// A DELIVERY NO BUILDER TAKES is acked when its job has ended, and left to its lease
// when the job still waits on a run.
func TestADeliveryNoBuilderTakesIsSettledForAJobThatEnded(t *testing.T) {
	h := newHarness(t)
	reachable := h.server.builders
	id := endedWithItsItem(t, h)
	h.server.builders = unreachable{Builders: reachable}

	require.True(t, h.mustStep(t))
	requireSettledCancelled(t, h, id)

	h.server.builders = reachable
	open := h.planned(t, testRef, shaOf(1))
	h.server.builders = unreachable{Builders: reachable}
	require.True(t, h.mustStep(t))
	ready, claimed := depthOf(t, h.work)
	require.Equal(t, []int{0, 1}, []int{ready, claimed}, "a job still waiting is redelivered when its lease lapses")
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, open))
}
