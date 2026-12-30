package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

// What a run writes is its builder's to keep (services/builder); these are what
// becomes of it on the job: the cids a record names, and when it names none.

func TestAFailedBuildKeepsWhatItPrintedBeforeItFailed(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "undefined: Frobnicate\n")
		return errors.New("compile error")
	}
	h.ran(t, id)

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, rec.status())
	require.Contains(t, rec.Reason, "compile error")
	require.Equal(t, "undefined: Frobnicate\nerror: compile error\n", h.assets.content(t, rec.Logs[stamp(int64(rec.Attempt))]),
		"what it printed, then why it failed: the record carries no reason anybody can read")
	h.letGo(t)
}

func TestAPanickingBuildKeepsWhatItPrinted(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "step 3 of 4\n")
		panic("nil map write")
	}
	h.ran(t, id)

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, rec.status())
	require.Contains(t, rec.Reason, "panicked")
	require.Equal(t, "step 3 of 4\nerror: builder panicked: nil map write\n", h.assets.content(t, rec.Logs[stamp(int64(rec.Attempt))]))
}

// A run the network lost after its cancel landed is abandoned, and nothing names what
// an abandoned run wrote: its log is checked only of a run the network carried.
func TestACancelledBuildStillGetsItsLog(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)

		h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
			fmt.Fprint(out, "installing dependencies\n")
			require.NoError(t, h.cancel(w.JobID))
			<-ctx.Done()
			return ctx.Err()
		}
		carried := h.carried(func() { h.ran(t, id) })

		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusCancelled, rec.status(),
			"the run's outcome must not overwrite the cancel")
		require.Equal(t, "cancelled", rec.Reason)
		if !carried {
			return false
		}
		require.Equal(t, "installing dependencies\nerror: context canceled\n", h.assets.content(t, rec.Logs[stamp(1)]),
			"and the log of the run that was cancelled is on the record")
		return true
	})
}

func TestAnAbandonedRunKeepsNothing(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(ctx context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "half a build\n")
		return ctx.Err()
	}

	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errShuttingDown)
	d, err := h.work.Claim()
	require.NoError(t, err)
	require.ErrorIs(t, h.run(ctx, d, h.builderID, h.onBuilder), errShuttingDown,
		"a builder in this process still answers, and the shutdown is what decides")

	require.Zero(t, h.assets.count(), "nothing this run made is stored")
	require.Empty(t, h.mustRecord(t, id).Logs)
	h.letGo(t)
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, id), "abandoned: its claim lapses and the queue hands it on")
}

func TestABuilderThatTurnsTheRunDownCostsTheRun(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		require.NoError(t, os.RemoveAll(h.logDir))
		require.NoError(t, os.WriteFile(h.logDir, nil, 0o600), "a file where the builder's log directory goes")

		h.builder.run = func(context.Context, builderclient.Work, builderclient.Output) error {
			t.Error("the run must not start without somewhere to write its log")
			return nil
		}
		var err error
		carried := h.carried(func() { err = h.runNext(t) })
		require.ErrorIs(t, err, errBuilderLost)
		require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, id), "the job is handed on, not failed")
		if !carried {
			return false
		}
		require.ErrorContains(t, err, "log directory")
		return true
	})
}

func TestABuilderWithNowhereToKeepAnythingBuildsAndKeepsNothing(t *testing.T) {
	h := newHarnessKeeping(t, nil)
	id := h.planned(t, testRef, testCommit)

	var assetErr error
	h.builder.run = func(ctx context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "building\n")
		assetErr = out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("the artifact"))
		return nil
	}
	h.ran(t, id)

	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(assetErr),
		"a build is told there is nowhere to put an artifact rather than told it worked")

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status())
	require.Empty(t, rec.Logs)
	require.Empty(t, rec.Assets)
	h.letGo(t)
}

// The run takes the store down, so a run the network lost is not run again here.
func TestAnAssetStoreThatRefusesTheLogLeavesTheJobWithoutOne(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		h.runs(t, testProject, testEnvironment)
		id := h.planned(t, testRef, testCommit)

		h.builder.run = func(ctx context.Context, _ builderclient.Work, out builderclient.Output) error {
			require.NoError(t, out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("the artifact")))
			fmt.Fprint(out, "built\n")
			h.assets.fail(errors.New("storage is down"))
			return nil
		}
		if !h.carried(func() { require.True(t, h.mustStep(t)) }) {
			require.Contains(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusSuccess, plmv1.JobStatus_JobStatusClaimed}, h.status(t, id),
				"a run the network lost leaves its job claimed")
			return false
		}

		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status())
		require.Empty(t, rec.Logs, "the log had nowhere to go")
		require.Equal(t, map[string]string{"prod/" + homeID: assetCID([]byte("the artifact"))}, rec.Assets,
			"and what DID reach the store is still named by the record")
		return true
	})
}

func TestASealThatOutlastsItsDeadlineCostsTheLogAndNotTheJob(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarnessCfg(t, func(c *Config) {
			c.PublishTimeout = 10 * time.Millisecond
		})
		id := h.planned(t, testRef, testCommit)
		h.unbuilt(t)
		h.serving(t, slowSeal{Builder: h.onBuilder})

		var err error
		if !h.carried(func() { err = h.runNext(t) }) {
			require.Contains(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusSuccess, plmv1.JobStatus_JobStatusClaimed}, h.status(t, id),
				"a run the network lost leaves its job claimed")
			return false
		}
		require.ErrorContains(t, err, "sealing its log")
		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status())
		require.Empty(t, rec.Logs)
		return true
	})
}

// slowSeal is a builder whose seal answers only once the caller gives up.
type slowSeal struct{ builderclient.Builder }

func (slowSeal) Seal(ctx context.Context, _ *builderv1.Sealing) (*builderv1.Sealed, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestALogTheBuilderCannotHandOverWholeIsNamedByNothing(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		// The plan's log let go, so the build's is the one file there.
		h.letGo(t)

		h.builder.run = func(context.Context, builderclient.Work, builderclient.Output) error {
			files, err := filepath.Glob(filepath.Join(h.logDir, "*.log"))
			if err != nil || len(files) != 1 {
				return errors.New("no log file")
			}
			// Not the builder's doing: the file is shortened under the builderclient.
			return os.Truncate(files[0], 0)
		}
		var err error
		if !h.carried(func() { err = h.runNext(t) }) {
			require.Contains(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusSuccess, plmv1.JobStatus_JobStatusClaimed}, h.status(t, id),
				"a run the network lost leaves its job claimed")
			return false
		}
		require.ErrorContains(t, err, "sealing its log")

		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status(),
			"the job settled before its log was kept, and does not hang on it")
		require.Empty(t, rec.Logs, "and nothing names a short log")
		return true
	})
}

func TestAnAssetStoreThatRefusesAnArtifactFailsTheBuild(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	h.assets.fail(errors.New("storage is down"))
	h.builder.run = func(ctx context.Context, _ builderclient.Work, out builderclient.Output) error {
		return out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("the artifact"))
	}
	h.ran(t, id)

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, rec.status())
	require.Contains(t, rec.Reason, "storage is down")
	require.Empty(t, rec.Assets)
}

func TestAStoredArtifactWithoutItsNamesFailsTheBuild(t *testing.T) {
	h := newHarness(t)
	rec := jobRecord{ID: jobIDOf(t, testCommit), Environment: testEnvironment, Attempt: 1}
	_, err := h.produced(t.Context(), rec, &builderv1.Built{Stored: []*builderv1.Stored{{ResourceId: homeID}}})
	require.ErrorContains(t, err, "names its resource and its cid")
}

func TestNothingIsLeftOnTheBuilderAfterARun(t *testing.T) {
	h := newHarness(t)

	type testCase struct {
		name   string
		commit string
		run    func(context.Context, builderclient.Work, builderclient.Output) error
	}
	for _, tc := range []testCase{
		{"a build that succeeded", "1111111111111111111111111111111111111111",
			func(context.Context, builderclient.Work, builderclient.Output) error { return nil }},
		{"a build that failed", "2222222222222222222222222222222222222222",
			func(context.Context, builderclient.Work, builderclient.Output) error {
				return errors.New("compile error")
			}},
		{"a build that panicked", "3333333333333333333333333333333333333333",
			func(context.Context, builderclient.Work, builderclient.Output) error { panic("nil map write") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := h.planned(t, testRef, tc.commit)
			h.builder.run = tc.run
			h.ran(t, id)
			h.letGo(t)
		})
	}
}

func TestSettleKeepsNothingForARecordThatIsGone(t *testing.T) {
	intact(t, settleKeepsNothingForARecordThatIsGone)
}

func settleKeepsNothingForARecordThatIsGone(t *testing.T) bool {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "built\n")
		h.records.erase(t, id)
		return nil
	}
	if !h.carried(func() { require.True(t, h.mustStep(t)) }) {
		// A run the network lost before it began leaves its job claimed, and one lost
		// after has erased it.
		rec, found, err := h.readRecord(id)
		require.NoError(t, err)
		require.True(t, !found || rec.status() == plmv1.JobStatus_JobStatusClaimed, "a run the network lost leaves its job claimed")
		return false
	}

	_, found, err := h.readRecord(id)
	require.NoError(t, err)
	require.False(t, found)

	ready, claimed := depthOf(t, h.work)
	require.Zero(t, ready)
	require.Zero(t, claimed, "the delivery is still acknowledged")
	require.Zero(t, h.assets.count(), "there is no record to name a log, so the log is not kept")
	h.letGo(t)
	return true
}

// ranOnTheBuilder is a run of id at attempt, ended on the harness's builder and left
// for its seal, having printed said.
func ranOnTheBuilder(t *testing.T, h *harness, id string, attempt uint32, said string) jobRecord {
	t.Helper()
	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, said)
		return nil
	}
	_, err := h.onBuilder.Build(t.Context(), builderclient.Work{JobID: id, Attempt: attempt, Environment: testEnvironment, ProjectID: "shop"})
	require.NoError(t, err)
	return jobRecord{ID: id, Attempt: attempt, Environment: testEnvironment, ProjectID: "shop"}
}

func TestACancelledJobWithNoOutputCostsNoEntry(t *testing.T) {
	h := newHarnessKeeping(t, nil)
	id := h.planned(t, testRef, testCommit)

	d, err := h.work.Claim()
	require.NoError(t, err)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusCancelled, "cancelled"))
	ran := ranOnTheBuilder(t, h, id, 1, "nowhere to put this\n")

	before := h.records.appliedEntries()
	require.NoError(t, h.settle(t.Context(), d, h.onBuilder, ran, produced{attempt: 1}, nil))
	require.Equal(t, before, h.records.appliedEntries(),
		"the ack is the one write, and it is the queue's: nothing produced is nothing to record")
}

func TestALogIsFiledUnderTheRunsAttemptAndNotTheRecordsAtSettleTime(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	d, err := h.work.Claim()
	require.NoError(t, err)

	rec := h.mustRecord(t, id)
	rec.Status = int32(plmv1.JobStatus_JobStatusClaimed)
	rec.Attempt = 7
	h.plantRecord(t, rec)

	ran := ranOnTheBuilder(t, h, id, 3, "what run three printed\n")
	require.NoError(t, h.settle(t.Context(), d, h.onBuilder, ran, produced{attempt: 3}, nil))

	require.Equal(t, map[string]string{stamp(3): assetCID([]byte("what run three printed\n"))},
		h.mustRecord(t, id).Logs)
}

func TestRecordingALogOnACancelledJobMovesNothingElse(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	d, err := h.work.Claim()
	require.NoError(t, err)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusCancelled, "cancelled"))
	ran := ranOnTheBuilder(t, h, id, 1, "cancelled midway\n")

	before := h.mustRecord(t, id)
	h.clock.advance(time.Hour)

	require.NoError(t, h.settle(t.Context(), d, h.onBuilder, ran, produced{attempt: 1}, nil))

	after := h.mustRecord(t, id)
	require.Equal(t, before.Status, after.Status)
	require.Equal(t, before.Reason, after.Reason)
	require.Equal(t, before.UpdatedAt, after.UpdatedAt, "the clock moved and the record must not")
	require.Equal(t, map[string]string{stamp(1): assetCID([]byte("cancelled midway\n"))}, after.Logs)

	require.Contains(t, h.terminal(t, id), terminalRow(time.Unix(after.UpdatedAt, 0), id),
		"the retention row still names the instant the job carries")
}

func TestASlowAssetStoreDoesNotStallEveryOtherJobOnTheNode(t *testing.T) {
	intact(t, aSlowAssetStoreDoesNotStallEveryOtherJobOnTheNode)
}

func aSlowAssetStoreDoesNotStallEveryOtherJobOnTheNode(t *testing.T) bool {
	const elsewhere = "github.com/acme/unrelated"

	h := newHarness(t)
	h.repos.add(elsewhere)
	id := h.planned(t, testRef, testCommit)

	storing := make(chan struct{})
	release := make(chan struct{})
	h.assets.block = release
	h.assets.onPut = func() { close(storing) }

	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "a build whose log is going to a store that has stopped\n")
		return nil
	}

	faults := h.net.faulted()
	settled := make(chan error, 1)
	go func() { _, err := h.step(context.Background()); settled <- err }()
	select {
	case <-storing:
	case err := <-settled:
		return lostBefore(t, h, id, faults, err)
	}

	enqueued := make(chan error, 1)
	go func() {
		_, err := rpctest.Again(t, func() ([]*plmv1.QueuedJob, error) {
			return h.enqueue(context.Background(), &plmv1.PushEvent{RepositoryKey: elsewhere, Ref: testRef, CommitSha: testCommit})
		})
		enqueued <- err
	}()

	select {
	case err := <-enqueued:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("a push for another repository is waiting on this node's asset store")
	}

	close(release)
	require.NoError(t, <-settled)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))
	return true
}

func TestALogCanReachTheStoreAndNoCidReachAnyJob(t *testing.T) {
	intact(t, aLogCanReachTheStoreAndNoCidReachAnyJob)
}

func aLogCanReachTheStoreAndNoCidReachAnyJob(t *testing.T) bool {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	// ONCE: the flap is this run's.
	h.assets.onStored = sync.OnceFunc(func() { h.store.stepDown() })
	h.builder.run = func(_ context.Context, w builderclient.Work, out builderclient.Output) error {
		fmt.Fprintf(out, "attempt %d printed this\n", w.Attempt)
		return nil
	}
	orphaned := assetCID([]byte("attempt 1 printed this\n"))

	var err error
	if !h.carried(func() { err = h.runNext(t) }) && h.assets.objects() == 0 {
		h.store.stepUp()
		require.Contains(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusSuccess, plmv1.JobStatus_JobStatusClaimed}, h.status(t, id),
			"a run the network lost leaves its job claimed")
		return false
	}
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))

	h.store.stepUp()

	require.Equal(t, 1, h.assets.objects(), "the store kept the log")
	require.Equal(t, "attempt 1 printed this\n", h.assets.content(t, orphaned))

	// THE JOB SETTLED FIRST, so it is done; the log it ends with is named by nothing,
	// with nothing in this service able to unreference it.
	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status())
	require.Empty(t, rec.Logs, "and no job names it")

	ready, claimed := depthOf(t, h.work)
	require.Zero(t, ready)
	require.Zero(t, claimed, "the ack landed, so there is no delivery left either")
	return true
}

func TestAJobReopenedWhileItsLogWasStoredKeepsThatLog(t *testing.T) {
	intact(t, aJobReopenedWhileItsLogWasStoredKeepsThatLog)
}

func aJobReopenedWhileItsLogWasStoredKeepsThatLog(t *testing.T) bool {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	storing := make(chan struct{})
	release := make(chan struct{})
	h.assets.block = release
	h.assets.onPut = func() { close(storing) }

	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "what the cancelled attempt printed\n")
		return nil
	}

	faults := h.net.faulted()
	stepped := make(chan error, 1)
	go func() { _, err := h.step(context.Background()); stepped <- err }()
	select {
	case <-storing:
	case err := <-stepped:
		return lostBefore(t, h, id, faults, err)
	}

	// THE JOB SETTLED BEFORE ITS LOG WENT, so a cancel is too late and a retry is
	// not: it takes jobLock, which the seal is not holding.
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))
	require.NoError(t, h.retry(id))
	close(release)
	require.NoError(t, <-stepped)

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, rec.status(),
		"the run that ended does not get to write over the attempt that replaced it")
	require.Equal(t,
		map[string]string{stamp(1): assetCID([]byte("what the cancelled attempt printed\n"))},
		rec.Logs, "and what it printed is still readable, under its own attempt")
	require.Equal(t, 1, h.assets.objects())

	ready, _ := depthOf(t, h.work)
	require.Equal(t, 1, ready, "the retry's item is there, and the requeue deduplicated against it")
	return true
}

func TestARecordThatWentWhileItsLogWasStoredIsNotWrittenBack(t *testing.T) {
	intact(t, aRecordThatWentWhileItsLogWasStoredIsNotWrittenBack)
}

func aRecordThatWentWhileItsLogWasStoredIsNotWrittenBack(t *testing.T) bool {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	storing := make(chan struct{})
	release := make(chan struct{})
	h.assets.block = release
	h.assets.onPut = func() { close(storing) }
	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "built\n")
		return nil
	}

	faults := h.net.faulted()
	stepped := make(chan error, 1)
	go func() { _, err := h.step(context.Background()); stepped <- err }()
	select {
	case <-storing:
	case err := <-stepped:
		return lostBefore(t, h, id, faults, err)
	}

	h.records.erase(t, id)
	close(release)
	require.NoError(t, <-stepped)

	_, found, err := h.readRecord(id)
	require.NoError(t, err)
	require.False(t, found, "a record nobody put back is a record that stayed gone")
	require.Equal(t, 1, h.assets.objects(), "and the log the store already took stays with it")
	return true
}

func TestAReopenedJobsLogReportsAStoreThatRefusedIt(t *testing.T) {
	intact(t, aReopenedJobsLogReportsAStoreThatRefusedIt)
}

func aReopenedJobsLogReportsAStoreThatRefusedIt(t *testing.T) bool {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	storing := make(chan struct{})
	release := make(chan struct{})
	h.assets.block = release
	h.assets.onPut = func() { close(storing) }
	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "built\n")
		return nil
	}

	faults := h.net.faulted()
	stepped := make(chan error, 1)
	go func() { stepped <- h.runNext(t) }()
	select {
	case <-storing:
	case err := <-stepped:
		require.ErrorIs(t, err, errBuilderLost)
		return lostBefore(t, h, id, faults, nil)
	}

	require.NoError(t, h.retry(id))
	h.records.failBatches(errors.New("the log is written and the store said no"))
	close(release)

	err := <-stepped
	require.ErrorContains(t, err, "the store said no")
	require.ErrorContains(t, err, "recording the output of")
	return true
}
