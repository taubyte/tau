package jobs

import (
	"context"
	"io"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// A CANCEL WHILE THE RUN IS IN A CRITICAL ZONE is refused, and the job settles as the
// run ends.
func TestACancelWhileTheRunIsInACriticalZoneIsRefused(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	var refused error
	h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		return out.Critical(ctx, "pinning", func(context.Context) error {
			refused = h.cancel(w.JobID)
			return nil
		})
	}
	h.ran(t, id)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(refused))
	require.ErrorContains(t, refused, "job "+id+" cannot be cancelled")
	require.ErrorContains(t, refused, "is pinning")
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))
}

// A RUN ITS BUILDER STOPPED FOR A CANCEL settles as cancelled, though it ends before
// the cancel's own entry lands; the cancel then finds it cancelled.
func TestARunItsBuilderStoppedSettlesCancelled(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.builder.run = func(ctx context.Context, w builderclient.Work, _ builderclient.Output) error {
		require.NoError(t, h.onBuilder.Cancel(ctx, &builderv1.Run{JobId: w.JobID, Attempt: w.Attempt}))
		<-ctx.Done()
		return ctx.Err()
	}
	h.ran(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
	require.Equal(t, "cancelled", h.mustRecord(t, id).Reason)
	require.NoError(t, h.cancel(id))
}

// A PLAN ITS BUILDER STOPPED queues nothing and is cancelled.
func TestAPlanItsBuilderStoppedQueuesNothing(t *testing.T) {
	h := newHarness(t)
	plan := h.push(t, testRef, testCommit)
	h.builder.plan = func(ctx context.Context, w builderclient.Work, _ io.Writer) ([]string, error) {
		require.NoError(t, h.onBuilder.Cancel(ctx, &builderv1.Run{JobId: w.JobID, Attempt: w.Attempt}))
		<-ctx.Done()
		return []string{testEnvironment}, nil
	}
	h.ran(t, plan)
	rec := h.mustRecord(t, plan)
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, rec.status())
	require.Empty(t, rec.Children)
}

// claimedAt is a job claimed by the builder at, its claim lasting for lasting from
// once the job is planned: a plan run the network lost moves the clock past its
// lapsed claim.
func (h *harness) claimedAt(t *testing.T, at string, lasting time.Duration) string {
	t.Helper()
	rec := h.mustRecord(t, h.planned(t, testRef, testCommit))
	until := h.clock.now().Add(lasting)
	rec.Status, rec.Attempt = int32(plmv1.JobStatus_JobStatusClaimed), 1
	rec.Holder, rec.Builder, rec.ClaimedUntil = h.host.ID().String(), at, until.UnixNano()
	h.plantRecord(t, rec)
	return rec.ID
}

// A CLAIMED JOB WHOSE BUILDER IS OUT OF REACH is not cancelled until its claim is over,
// and its last critical zone with it: the run may still be publishing.
func TestACancelWaitsOutABuilderOutOfReach(t *testing.T) {
	for name, at := range map[string]func(t *testing.T, h *harness) string{
		"a builder gone": func(t *testing.T, h *harness) string { return h.net.instance(t).ID().String() },
		"no builder":     func(*testing.T, *harness) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := h.claimedAt(t, at(t, h), time.Minute)

			err := h.server.cancel(t.Context(), id)
			require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
			require.ErrorContains(t, err, "its builder did not answer the cancel")
			require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, id))

			h.clock.advance(time.Minute + builderclient.CriticalWithin)
			require.Error(t, h.server.cancel(t.Context(), id), "a zone may still be ending")
			h.clock.advance(time.Second)
			require.NoError(t, h.cancel(id))
			require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
		})
	}
}

// reclaiming is the builders of a job claimed again each time its run is asked to
// stop, times times.
type reclaiming struct {
	Builders
	h     *harness
	t     *testing.T
	times int
}

func (r *reclaiming) At(peer.ID) (builderclient.Builder, error) { return reclaimed{r: r}, nil }

// reclaimed is a builder that stops what it is asked to, as a later claim lands.
type reclaimed struct {
	builderclient.Builder
	r *reclaiming
}

func (b reclaimed) Cancel(_ context.Context, run *builderv1.Run) error {
	if b.r.times > 0 {
		b.r.times--
		rec := b.r.h.mustRecord(b.r.t, run.GetJobId())
		rec.Attempt++
		b.r.h.plantRecord(b.r.t, rec)
	}
	return nil
}

// A JOB CLAIMED AGAIN AS IT IS CANCELLED has its new run asked in turn, a few times.
func TestACancelAsksAgainForAJobClaimedAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		times     int
		cancelled bool
	}{
		"once":           {times: 1, cancelled: true},
		"time and again": {times: cancelTries},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := h.claimedAt(t, h.builderID.String(), time.Minute)
			h.server.builders = &reclaiming{Builders: h.server.builders, h: h, t: t, times: tc.times}
			err := h.server.cancel(t.Context(), id)
			if tc.cancelled {
				require.NoError(t, err)
				require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
				return
			}
			require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
			require.ErrorContains(t, err, "was claimed again while it was cancelled")
			require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, id))
		})
	}
}

// A RUN PAST ITS CLAIM'S DEADLINE fails: its builder ends it, and nothing cancels it.
func TestARunPastItsDeadlineFailsAndIsNotCancelled(t *testing.T) {
	store := newStore()
	h := newHarnessRigged(t, store, store, func(c *Config) { c.BuildTimeout = 50 * time.Millisecond }, newAssets())
	id := h.planned(t, testRef, testCommit)
	h.builder.run = func(ctx context.Context, _ builderclient.Work, _ builderclient.Output) error {
		<-ctx.Done()
		return ctx.Err()
	}
	h.ran(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, h.status(t, id))
	require.Contains(t, h.mustRecord(t, id).Reason, context.DeadlineExceeded.Error())
}
