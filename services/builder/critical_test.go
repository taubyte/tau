package builder

import (
	"context"
	"io"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
)

func runOf(w builderclient.Work) *builderv1.Run {
	return &builderv1.Run{JobId: w.JobID, Attempt: w.Attempt}
}

// notCancellable is err a refused cancel, saying why.
func notCancellable(t *testing.T, err error, why string) {
	t.Helper()
	require.ErrorIs(t, err, builderclient.ErrNotCancellable)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, why)
}

// cancelledInside is a run that tries to cancel itself from inside a critical zone.
type cancelledInside struct {
	runs    *Runs
	refused chan error
}

func (cancelledInside) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) {
	return nil, nil
}

func (c cancelledInside) Run(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
	return out.Critical(ctx, "pinning", func(context.Context) error {
		c.refused <- c.runs.Cancel(ctx, runOf(w))
		return nil
	})
}

// A RUN IN A CRITICAL ZONE REFUSES A CANCEL, says what it is doing, and carries on.
func TestARunInACriticalZoneRefusesACancel(t *testing.T) {
	c := cancelledInside{refused: make(chan error, 1)}
	c.runs = newTestRuns(t, &c, nil, Logs{})
	b, err := c.runs.Build(t.Context(), work("zoned", "prod"))
	require.NoError(t, err)
	notCancellable(t, <-c.refused, "job zoned is pinning")
	require.Empty(t, b.GetError())
	require.False(t, b.GetCancelled())
}

// hangs is a run whose critical zone never ends of itself.
type hangs struct{}

func (hangs) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) { return nil, nil }

func (hangs) Run(ctx context.Context, _ builderclient.Work, out builderclient.Output) error {
	return out.Critical(ctx, "pinning", func(zone context.Context) error {
		<-zone.Done()
		return context.Cause(zone)
	})
}

// A CRITICAL ZONE ALWAYS ENDS: past its bound, its step's context is.
func TestACriticalZoneEndsAfterItsBound(t *testing.T) {
	r := newTestRuns(t, hangs{}, nil, Logs{})
	r.criticalWithin = 20 * time.Millisecond
	b, err := r.Build(t.Context(), work("hung", "prod"))
	require.NoError(t, err)
	require.Equal(t, "builder: pinning took longer than 20ms", b.GetError())
}

// outlives is a run whose critical zone waits out the run's own deadline.
type outlives struct{}

func (outlives) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) {
	return nil, nil
}

func (outlives) Run(ctx context.Context, _ builderclient.Work, out builderclient.Output) error {
	return out.Critical(ctx, "pinning", func(zone context.Context) error {
		<-ctx.Done()
		return zone.Err()
	})
}

// A ZONE ENTERED IN TIME FINISHES, though the run's deadline passes while it runs.
func TestACriticalZoneOutlivesTheRunsDeadline(t *testing.T) {
	r := newTestRuns(t, outlives{}, nil, Logs{})
	w := work("late", "prod")
	w.Within = 10 * time.Millisecond
	b, err := r.Build(t.Context(), w)
	require.NoError(t, err)
	require.Empty(t, b.GetError())
}

// cancelledFirst is a run cancelled before it reaches its critical zone.
type cancelledFirst struct{ runs *Runs }

func (cancelledFirst) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) {
	return nil, nil
}

func (c cancelledFirst) Run(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
	if err := c.runs.Cancel(ctx, runOf(w)); err != nil {
		return err
	}
	return out.Critical(ctx, "pinning", func(context.Context) error {
		panic("a cancelled run entered a critical zone")
	})
}

// A CANCELLED RUN ENTERS NO ZONE, and ends cancelled.
func TestACancelledRunEntersNoCriticalZone(t *testing.T) {
	c := cancelledFirst{}
	c.runs = newTestRuns(t, &c, nil, Logs{})
	b, err := c.runs.Build(t.Context(), work("cancelled", "prod"))
	require.NoError(t, err)
	require.Equal(t, "builder: the run ended before pinning: context canceled", b.GetError())
	require.True(t, b.GetCancelled())
}

// nests is a run with a critical zone inside another.
type nests struct {
	runs    *Runs
	refused chan error
}

func (nests) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) { return nil, nil }

func (n nests) Run(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
	return out.Critical(ctx, "pinning", func(zone context.Context) error {
		if err := out.Critical(zone, "signing", func(context.Context) error { return nil }); err != nil {
			return err
		}
		n.refused <- n.runs.Cancel(ctx, runOf(w))
		return nil
	})
}

// A ZONE INSIDE A ZONE IS THE OUTER ONE: its end leaves the outer still refusing.
func TestAZoneInsideAZoneIsTheOuterOne(t *testing.T) {
	n := nests{refused: make(chan error, 1)}
	n.runs = newTestRuns(t, &n, nil, Logs{})
	b, err := n.runs.Build(t.Context(), work("nested", "prod"))
	require.NoError(t, err)
	require.Empty(t, b.GetError())
	notCancellable(t, <-n.refused, "job nested is pinning")
}

// holds is manifests' table holding a publish until the test lets it through.
type holds struct {
	manifests.Table
	entered chan struct{}
	release chan struct{}
}

func (h holds) Publish(ctx context.Context, p manifests.Publication) (manifests.ObjectID, error) {
	h.entered <- struct{}{}
	<-h.release
	return h.Table.Publish(ctx, p)
}

// PUBLISHING IS A CRITICAL ZONE: a cancel while it goes on is refused, the run
// publishes, and once it has a cancel is refused as a run that has ended.
func TestARunPublishingRefusesACancel(t *testing.T) {
	store := &keeper{}
	table := holds{Table: manifeststest.Memory(t), entered: make(chan struct{}), release: make(chan struct{})}
	r := runsOver(t, pushed{&push{compiled: cut()}}, store, table)
	w := work("publishing", "prod")
	done := make(chan *builderv1.Built, 1)
	go func() {
		b, err := r.Build(context.Background(), w)
		require.NoError(t, err)
		done <- b
	}()
	<-table.entered
	notCancellable(t, r.Cancel(t.Context(), runOf(w)), "job publishing is publishing")
	close(table.release)
	b := <-done
	require.Empty(t, b.GetError())
	require.False(t, b.GetCancelled())
	require.Equal(t, uint64(1), pointer(t, r, w).Revision)
	notCancellable(t, r.Cancel(t.Context(), runOf(w)), "job publishing's run has ended")
}

// A RUN CANCELLED BEFORE IT ARRIVED is turned away when it does, until an unsealed
// log would have been dropped; another attempt is another run.
func TestARunCancelledBeforeItArrivesIsTurnedAway(t *testing.T) {
	r := newTestRuns(t, says{lines: "built\n"}, nil, Logs{SealWithin: 50 * time.Millisecond})
	w := work("early", "prod")
	require.NoError(t, r.Cancel(t.Context(), runOf(w)))
	require.NoError(t, r.Cancel(t.Context(), runOf(w)), "twice is once")
	_, err := r.Build(t.Context(), w)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorIs(t, err, builderclient.ErrTurnedAway)
	require.ErrorContains(t, err, "job early was cancelled before its run arrived")

	again := w
	again.Attempt = 2
	b, err := r.Build(t.Context(), again)
	require.NoError(t, err)
	require.Empty(t, b.GetError())

	require.Eventually(t, func() bool {
		_, err := r.Build(t.Context(), w)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "a cancel is forgotten in time")
}

// A PLAN A CANCEL STOPPED names no environment to queue.
func TestACancelledPlanNamesNoEnvironment(t *testing.T) {
	plan := newWaits()
	r := newTestRuns(t, plan, nil, Logs{})
	done := make(chan *builderv1.Planned, 1)
	go func() {
		p, err := r.Plan(context.Background(), work("plan", ""))
		require.NoError(t, err)
		done <- p
	}()
	<-plan.started
	require.NoError(t, r.Cancel(t.Context(), runOf(work("plan", ""))))
	p := <-done
	require.True(t, p.GetCancelled())
	require.Empty(t, p.GetEnvironments())
	require.Equal(t, context.Canceled.Error(), p.GetError())
}

// CLOSING forgets every run turned away.
func TestClosingRunsForgetsWhatTheyTurnAway(t *testing.T) {
	r := newTestRuns(t, says{}, nil, Logs{})
	require.NoError(t, r.Cancel(t.Context(), &builderv1.Run{JobId: "early", Attempt: 1}))
	require.NoError(t, r.Close())
	require.Empty(t, r.turnedAway)
}
