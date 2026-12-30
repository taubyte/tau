package jobs

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

const unknownJobID = "0000000000000000000000000000000000000000000000000000000000000000"

func TestEveryJobRPCRefusesAMalformedIDBeforeReadingAnything(t *testing.T) {
	h := newHarness(t)

	for name, call := range map[string]func(string) error{
		"get":    func(id string) error { _, err := h.job(id); return err },
		"cancel": h.cancel,
		"retry":  h.retry,
	} {
		t.Run(name, func(t *testing.T) {
			for _, bad := range []string{"", "../../etc/passwd", strings.Repeat("a", 63), strings.Repeat("A", 64), "-" + strings.Repeat("a", 63), "a/b"} {
				require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(call(bad)),
					"%q must be refused", bad)
			}
			require.Equal(t, connect.CodeNotFound, connect.CodeOf(call(unknownJobID)))
		})
	}
}

func TestEveryJobRPCIsLeaderOnly(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.store.stepDown()

	_, err := h.job(id)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(h.server.cancel(t.Context(), id)))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(h.retry(id)))
	require.Equal(t, connect.CodeUnavailable,
		connect.CodeOf(h.list("p", func(*plmv1.JobRef) error { return nil })))
}

func TestGetCarriesTheCidsOfEveryAttemptAndResource(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	rec := h.mustRecord(t, id)
	rec.Attempt = 2
	rec.Logs = map[string]string{stamp(1): "cid-log-1", stamp(2): "cid-log-2"}
	rec.Assets = map[string]string{"prod/" + homeID: "cid-a-2"}
	h.plantRecord(t, rec)

	job, err := h.job(id)
	require.NoError(t, err)

	require.Equal(t, id, job.GetId())
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, job.GetStatus())
	require.Equal(t, testRepo, job.GetRepositoryKey())
	require.Equal(t, testRef, job.GetRef())
	require.Equal(t, testCommit, job.GetCommitSha())
	require.Equal(t, int32(2), job.GetAttempt())

	require.Equal(t, map[string]string{stamp(1): "cid-log-1", stamp(2): "cid-log-2"}, job.GetLogs(),
		"keyed by the attempt, which sorts causally — v1 keys this map by a wall clock")
	require.Equal(t, map[string]string{"prod/" + homeID: "cid-a-2"}, job.GetAssetCid())
}

func TestGetHandsOutACopyOfTheMapsAndNotTheRecords(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	rec := h.mustRecord(t, id)
	rec.Logs = map[string]string{stamp(1): "cid-log-1"}
	h.plantRecord(t, rec)

	first, err := h.job(id)
	require.NoError(t, err)
	first.GetLogs()["invented"] = "cid-nothing"

	second, err := h.job(id)
	require.NoError(t, err)
	require.Equal(t, map[string]string{stamp(1): "cid-log-1"}, second.GetLogs())
}

func TestGetAnswersAJobThatHasProducedNothingWithEmptyMaps(t *testing.T) {
	h := newHarness(t)

	job, err := h.job(h.planned(t, testRef, testCommit))
	require.NoError(t, err)
	require.NotNil(t, job.GetLogs())
	require.Empty(t, job.GetLogs())
	require.NotNil(t, job.GetAssetCid())
	require.Empty(t, job.GetAssetCid())
}

func TestListStreamsAProjectsJobIDs(t *testing.T) {
	h := newHarness(t)
	project := testProject

	want := map[string]bool{}
	for _, ref := range []string{"refs/heads/main", "refs/heads/next", "refs/heads/other"} {
		want[h.push(t, ref, testCommit)] = true
	}

	var got []string
	require.NoError(t, h.list(project, func(ref *plmv1.JobRef) error {
		got = append(got, ref.GetId())
		return nil
	}))

	require.Len(t, got, 3)
	for _, id := range got {
		require.True(t, want[id], "%s is not one of this project's jobs", id)
	}

	// Another project's listing is empty rather than everybody's.
	require.NoError(t, h.list("someone-else", func(*plmv1.JobRef) error {
		t.Fatal("a project must only list its own jobs")
		return nil
	}))
}

func TestListRefusesAnEmptyProjectAndPropagatesASendFailure(t *testing.T) {
	h := newHarness(t)
	h.planned(t, testRef, testCommit)

	require.Equal(t, connect.CodeInvalidArgument,
		connect.CodeOf(h.list("", func(*plmv1.JobRef) error { return nil })))

	sendErr := errors.New("client went away")
	require.ErrorIs(t, h.list(testProject, func(*plmv1.JobRef) error { return sendErr }), sendErr)
}

func TestListReportsAProjectRowItCannotDecode(t *testing.T) {
	h := newHarness(t)
	h.records.put(t, projectRows("p")+"!!!", nil)

	require.Equal(t, connect.CodeInternal,
		connect.CodeOf(h.list("p", func(*plmv1.JobRef) error { return nil })))
}

func TestCancelEndsTheJobAndTakesTheItemOutOfTheQueue(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	require.NoError(t, h.cancel(id))
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
	require.Empty(t, h.open(t, testRepo), "a finished job is not open")
	require.Len(t, h.terminal(t, id), 1)

	// The open row and the queue item are the two halves of one fact, so both
	// go: a repository told it has nothing outstanding, with a delivery still
	// queued for it, is the disagreement this layout exists to prevent.
	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 0, ready)
	require.Equal(t, 0, claimed)

	require.False(t, h.mustStep(t), "there is nothing left to claim")
	require.Empty(t, h.builder.seen(), "a cancelled job must not be run")
}

func TestACancelledJobLeavesNoWorkBehindItInTheQueue(t *testing.T) {
	t.Run("the builder reaches the live job in the very next cycle", func(t *testing.T) {
		intact(t, func(t *testing.T) bool {
			h := newHarness(t)
			// IN PUSH ORDER, so the cancelled job is the one a claim would reach first.
			jobs := h.plannedEach(t, testRef, "refs/heads/other")
			cancelled, live := jobs[0], jobs[1]
			built := len(h.builder.seen())

			require.NoError(t, h.cancel(cancelled))

			ready, _ := depthOf(t, h.work)
			require.Equal(t, 1, ready, "only the job somebody still wants built is queued")

			carried := h.carried(func() { h.ran(t, live) })
			require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, live),
				"a cancelled job must not spend the cycle the live one needed")
			require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, cancelled))
			if !carried {
				return false
			}
			require.Len(t, h.builder.seen(), built+1)
			require.Equal(t, live, h.builder.seen()[built].JobID)
			return true
		})
	})

	t.Run("a leader that runs no builds claims nothing, so nothing would ever reap it", func(t *testing.T) {
		h := newHarnessWithoutBuilders(t)
		id := h.push(t, testRef, testCommit)

		require.NoError(t, h.cancel(id))

		// This node never claims (withBuilders: a voter need not dispatch), so
		// the claim path cannot be what drops the item. Nothing else would.
		require.False(t, h.mustStep(t))
		ready, claimed := depthOf(t, h.work)
		require.Equal(t, 0, ready)
		require.Equal(t, 0, claimed)
	})
}

func TestCancellingACancelledJobIsTheOutcomeTheCallerAskedFor(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	require.NoError(t, h.cancel(id))
	require.NoError(t, h.cancel(id))
}

func TestCancellingAFinishedJobIsAFailedPrecondition(t *testing.T) {
	for _, status := range []plmv1.JobStatus{
		plmv1.JobStatus_JobStatusSuccess, plmv1.JobStatus_JobStatusFailed,
	} {
		t.Run(status.String(), func(t *testing.T) {
			h := newHarness(t)
			id := h.planned(t, testRef, testCommit)
			require.NoError(t, h.finishNow(t, id, status, ""))

			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(h.cancel(id)))
		})
	}
}

func TestCancellingAJobWhoseItemIsAlreadyGoneIsNotAnError(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	d, err := h.work.Claim()
	require.NoError(t, err)
	require.NoError(t, h.work.Ack(d))

	require.NoError(t, h.cancel(id))
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
}

func TestCancelReportsAWithdrawalThatFailedAndTheNextCancelFinishesIt(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	// The cancelled event lands, and the withdrawal's queue entry does not.
	h.store.failBatches(errors.New("log is full"))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(h.server.cancel(t.Context(), id)))

	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id),
		"the event is what cancels the job, and it landed")
	ready, _ := depthOf(t, h.work)
	require.Equal(t, 1, ready, "the item the entry did not remove is still there")

	h.store.failBatches(nil)
	require.NoError(t, h.cancel(id))

	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 0, ready)
	require.Equal(t, 0, claimed)
}

func TestCancelReportsAStoreThatRefusedTheWrite(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.records.failBatches(errors.New("the store is full"))

	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(h.server.cancel(t.Context(), id)))
}

func TestRetryOnANonTerminalJobIsRefusedRatherThanSilentlyIgnored(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(h.retry(id)))

	rec := h.mustRecord(t, id)
	rec.Status = int32(plmv1.JobStatus_JobStatusClaimed)
	rec.Attempt = 1
	h.plantRecord(t, rec)

	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(h.retry(id)))
}

func TestRetryReopensAndReQueuesWithoutLosingHistory(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	rec := h.mustRecord(t, id)
	rec.Attempt = 1
	rec.Logs = map[string]string{stamp(1): "cid-log-1"}
	h.plantRecord(t, rec)

	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusFailed, "it broke"))

	d, err := h.work.Claim()
	require.NoError(t, err)
	require.NoError(t, h.work.Ack(d))

	require.NoError(t, h.retry(id))

	reopened := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, reopened.status())
	require.Equal(t, uint32(2), reopened.Attempt,
		"the counter keeps going up, it does not reset: the failure ended a second attempt")
	require.Empty(t, reopened.Reason)
	require.Len(t, h.open(t, testRepo), 1, "reopened means open again")

	ready, _ := depthOf(t, h.work)
	require.Equal(t, 1, ready)

	job, err := h.job(id)
	require.NoError(t, err)
	require.Equal(t, map[string]string{stamp(1): "cid-log-1"}, job.GetLogs(),
		"the previous run's log survives a retry")
}

func TestRetryReportsAStoreThatRefusedTheWrite(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusFailed, "x"))

	h.records.failBatches(errors.New("the store is full"))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(h.retry(id)))
}

func TestACorruptEventIsInternalOnEveryRead(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.records.garble(t, id)

	_, err := h.job(id)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	require.Equal(t, connect.CodeInternal, connect.CodeOf(h.cancel(id)))
	require.Equal(t, connect.CodeInternal, connect.CodeOf(h.retry(id)))
}

func TestRetryReportsAPushThatFailsAfterTheJobWasReopened(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusFailed, "x"))

	d, err := h.work.Claim()
	require.NoError(t, err)
	require.NoError(t, h.work.Ack(d))

	h.store.failBatches(errors.New("log is full"))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(h.retry(id)))
}

func TestRetryRemovesTheRetentionRowItActuallyWrote(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	h.clock.advance(5 * time.Minute)
	require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusFailed, "x"))

	rec := h.mustRecord(t, id)
	require.NotEqual(t, rec.CreatedAt, rec.UpdatedAt, "a build that took no time proves nothing here")
	require.Equal(t, []string{terminalRow(time.Unix(rec.UpdatedAt, 0), id)}, h.terminal(t, id),
		"the retention row is keyed by the second the job says it finished")

	d, err := h.work.Claim()
	require.NoError(t, err)
	require.NoError(t, h.work.Ack(d))

	h.clock.advance(time.Hour)
	require.NoError(t, h.retry(id))

	require.Empty(t, h.terminal(t, id), "a reopened job is not retained history")
}

func TestASuccessfulBuildPointsTheDeploymentAtWhatItMade(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newWireHarness(t)
		h.runs(t, testProject, "prod")
		id := h.planned(t, testRef, testCommit)

		h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
			return out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("the artifact"))
		}
		if !h.carried(func() { h.ran(t, id) }) {
			h.rebuilt(t, id)
			return false
		}

		cid, err := h.built(h.mustRecord(t, id).ProjectID, "prod", homeID)
		require.NoError(t, err)
		require.Equal(t, assetCID([]byte("the artifact")), cid)

		// AND IT IS THE SAME CID THE RECORD CARRIES, because both come out of one
		// produced value.
		require.Equal(t, cid, h.mustRecord(t, id).Assets["prod/"+homeID])
		return true
	})
}

// A BUILD NO REVISION PINS DID NOT SUCCEED: no worker would find it.
func TestABuildThatCouldNotSayWhatItBuiltFails(t *testing.T) {
	h := newWireHarness(t)
	h.runs(t, testProject, "prod")
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		return out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("the artifact"))
	}
	h.net.manifests.Close()
	h.ran(t, id)

	record := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, record.status())
	require.Contains(t, record.Reason, "builder: reading what prod runs")
	require.Empty(t, h.lastCommit(testProject, testRepo, testRef, testEnvironment),
		"and the ref did not move, so the next build is a full one")
}

// A CONFIGURATION PUSH'S DEPLOYMENT IS PUBLISHED BY ITS BUILDER once its run
// succeeded, one revision past what the environment runs; one that compiled to what
// already runs moves nothing, and the log says which.
func TestADeploymentIsPublishedOneRevisionPastWhatRuns(t *testing.T) {
	intact(t, aDeploymentIsPublishedOneRevisionPastWhatRuns)
}

// aDeploymentIsPublishedOneRevisionPastWhatRuns checks what each run published, and
// what its log says of it only of runs the network carried intact: a run it lost
// is run again, and that run finds its revision already published.
func aDeploymentIsPublishedOneRevisionPastWhatRuns(t *testing.T) bool {
	h := newWireHarness(t)
	compiled := []byte("prod as compiled")
	views := []manifests.View{{Destination: "region-1", Compiled: []byte("region-1's view"), Hosts: []string{"shop.example.com"}}}
	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		return out.Deploy(manifests.Publication{Compiled: compiled, Hosts: []string{"shop.example.com"}, Views: views})
	}
	carried := true
	logged := func(log, says string) {
		t.Helper()
		if carried {
			require.Contains(t, log, says)
		}
	}
	deployed := func(commit string) (manifests.Pointer, string) {
		t.Helper()
		h.clock.advance(time.Second)
		id := h.planned(t, testRef, commit)
		carried = h.carried(func() { h.ran(t, id) }) && carried
		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status(), rec.Reason)
		p, err := rpctest.Again(t, func() (manifests.Pointer, error) {
			return h.manifests.Resolve(t.Context(), testProject, testEnvironment)
		})
		require.NoError(t, err)
		if !carried {
			return p, ""
		}
		return p, h.assets.content(t, rec.Logs[stamp(1)])
	}

	p, log := deployed(testCommit)
	require.Equal(t, uint64(1), p.Revision)
	require.Equal(t, manifests.IDOf(compiled), p.Object)
	require.Equal(t, []string{"shop.example.com"}, p.Hosts)
	logged(log, "prod published as revision 1 ("+string(p.Object)+")")
	m, err := rpctest.Again(t, func() (manifests.Manifest, error) {
		m, _, err := h.manifests.Manifest(t.Context(), testProject, testEnvironment)
		return m, err
	})
	require.NoError(t, err)
	require.Equal(t, manifests.IDOf(views[0].Compiled), m.Views["region-1"], "under its own project and environment, cut as compiled")

	p, log = deployed("89abcdef0123456789abcdef0123456789abcdef")
	require.Equal(t, uint64(1), p.Revision)
	logged(log, "prod unchanged at revision 1")

	// A NEW SET OF DESTINATIONS IS A NEW REVISION, though the whole object is the same.
	views = append(views, manifests.View{Destination: "region-2", Compiled: []byte("region-2's view")})
	p, log = deployed("1111111111111111111111111111111111111111")
	require.Equal(t, uint64(2), p.Revision)
	logged(log, "prod published as revision 2")

	compiled = []byte("prod as compiled again, changed")
	p, _ = deployed("fedcba9876543210fedcba9876543210fedcba98")
	require.Equal(t, uint64(3), p.Revision)
	require.Equal(t, manifests.IDOf(compiled), p.Object)
	return carried
}

// A DEPLOYMENT ITS BUILDER COULD NOT PUBLISH IS A FAILED JOB, whose log says why, and
// a run that failed publishes nothing it compiled.
func TestADeploymentThatCannotBePublishedFailsItsJob(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newWireHarness(t)
		h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
			if err := out.Deploy(manifests.Publication{Compiled: []byte("prod")}); err != nil {
				return err
			}
			return errors.New("a bare path did not build")
		}
		id := h.planned(t, testRef, testCommit)
		h.ran(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusFailed, h.mustRecord(t, id).status())
		_, err := rpctest.Again(t, func() (manifests.Pointer, error) {
			return h.manifests.Resolve(t.Context(), testProject, testEnvironment)
		})
		require.ErrorIs(t, err, manifests.ErrNotPublished, "what a failed run compiled never runs")

		h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
			return out.Deploy(manifests.Publication{Compiled: []byte("prod")})
		}
		h.net.manifests.Close()
		h.clock.advance(time.Second)
		id = h.planned(t, testRef, "89abcdef0123456789abcdef0123456789abcdef")
		carried := h.carried(func() { h.ran(t, id) })
		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusFailed, rec.status())
		require.Contains(t, rec.Reason, "builder: reading what prod runs")
		if !carried {
			return false
		}
		require.Contains(t, h.assets.content(t, rec.Logs[stamp(1)]), "error: builder: reading what prod runs")
		return true
	})
}

// A PUSH THAT FEEDS NO ENVIRONMENT, a feature branch or a tag in no format, is not
// a failure: its plan succeeds having queued nothing.
func TestAPushFeedingNoEnvironmentSucceedsHavingQueuedNothing(t *testing.T) {
	h := newHarness(t)
	h.builder.plan = func(context.Context, builderclient.Work, io.Writer) ([]string, error) {
		return nil, nil
	}
	plan := h.push(t, "refs/tags/v1.2.3", testCommit)
	h.ran(t, plan)

	rec := h.mustRecord(t, plan)
	require.Equal(t, int32(plmv1.JobStatus_JobStatusSuccess), rec.Status, rec.Reason)
	require.Empty(t, rec.Children)
	require.Empty(t, rec.Reason)
	require.False(t, h.mustStep(t), "nothing was queued to build")
	require.Empty(t, h.builder.work, "and nothing was built")
}

// AN ENVIRONMENT PINS THE COMMIT ITS JOB BUILT, and runs what it built of it: the
// project, the environment, the resource and the commit name an artifact.
func TestEachEnvironmentPinsTheCommitItBuilt(t *testing.T) {
	intact(t, eachEnvironmentPinsTheCommitItBuilt)
}

func eachEnvironmentPinsTheCommitItBuilt(t *testing.T) bool {
	h := newWireHarness(t)
	h.runs(t, testProject, "prod", "preview")
	h.builder.plan = func(context.Context, builderclient.Work, io.Writer) ([]string, error) {
		return []string{"prod", "preview"}, nil
	}
	plan := h.push(t, testRef, testCommit)

	// ONE JOB PER ENVIRONMENT, each building the commit pushed for itself.
	h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		return out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("built for "+w.Environment+" at "+w.CommitSHA))
	}
	h.ran(t, plan)
	children := h.mustRecord(t, plan).Children
	require.Len(t, children, 2)
	if !h.carried(func() { h.ran(t, children...) }) {
		for _, id := range children {
			h.rebuilt(t, id)
		}
		return false
	}

	project := h.mustRecord(t, plan).ProjectID
	for _, environment := range []string{"prod", "preview"} {
		commit, cid, err := h.pinned(project, environment, homeID)
		require.NoError(t, err)
		require.Equal(t, testCommit, commit, "%s pins the commit its job built", environment)
		require.Equal(t, assetCID([]byte("built for "+environment+" at "+testCommit)), cid, "%s runs its own build", environment)
	}

	_, err := h.built(project, "prod", elsewhereID)
	require.ErrorIs(t, err, errNotBuilt)
	return true
}

// A CODE PUSH PUBLISHES WHAT THE ENVIRONMENT RUNS AGAIN, its objects, views and names
// unchanged, pinning the commit it built; a configuration push after carries every pin
// forward, and nothing changed moves nothing.
func TestACodePushPinsItsCommitInWhatTheEnvironmentRuns(t *testing.T) {
	intact(t, aCodePushPinsItsCommitInWhatTheEnvironmentRuns)
}

// aCodePushPinsItsCommitInWhatTheEnvironmentRuns checks what each run published, and
// what its log says of it only of runs the network carried intact: a run it lost
// is run again, and that run finds its revision already published.
func aCodePushPinsItsCommitInWhatTheEnvironmentRuns(t *testing.T) bool {
	h := newWireHarness(t)
	compiled := []byte("prod as compiled")
	views := []manifests.View{{Destination: "region-1", Compiled: []byte("region-1's view"), Hosts: []string{"shop.example.com"}}}
	configures := func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		return out.Deploy(manifests.Publication{Compiled: compiled, Hosts: []string{"shop.example.com"}, Views: views})
	}
	builds := func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		return out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("built at "+w.CommitSHA))
	}
	carried := true
	logged := func(log, says string) {
		t.Helper()
		if carried {
			require.Contains(t, log, says)
		}
	}
	pushed := func(commit string, run func(context.Context, builderclient.Work, builderclient.Output) error) (manifests.Pointer, manifests.Manifest, string) {
		t.Helper()
		h.builder.run = run
		h.clock.advance(time.Second)
		id := h.planned(t, testRef, commit)
		carried = h.carried(func() { h.ran(t, id) }) && carried
		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status(), rec.Reason)
		p, err := rpctest.Again(t, func() (manifests.Pointer, error) {
			return h.manifests.Resolve(t.Context(), testProject, testEnvironment)
		})
		require.NoError(t, err)
		m, err := rpctest.Again(t, func() (manifests.Manifest, error) {
			m, _, err := h.manifests.Manifest(t.Context(), testProject, testEnvironment)
			return m, err
		})
		require.NoError(t, err)
		if !carried {
			return p, m, ""
		}
		return p, m, h.assets.content(t, rec.Logs[stamp(1)])
	}

	first, _, _ := pushed(testCommit, configures)
	require.Empty(t, first.Builds)

	const code = "89abcdef0123456789abcdef0123456789abcdef"
	p, m, log := pushed(code, builds)
	require.Equal(t, uint64(2), p.Revision)
	require.Equal(t, first.Object, p.Object, "the same object")
	require.Equal(t, first.Hosts, p.Hosts)
	require.Equal(t, map[string]string{homeID: code}, p.Builds)
	require.Equal(t, manifests.IDOf(views[0].Compiled), m.Views["region-1"], "and the same views")
	require.Equal(t, []string{"shop.example.com"}, m.Hosts["region-1"])
	logged(log, "prod published as revision 2")
	logged(log, "running "+code+" for 1 resources")

	_, _, log = pushed("1111111111111111111111111111111111111111", configures)
	logged(log, "prod unchanged at revision 2")

	compiled = []byte("prod as compiled again, changed")
	p, _, _ = pushed("fedcba9876543210fedcba9876543210fedcba98", configures)
	require.Equal(t, uint64(3), p.Revision)
	require.Equal(t, manifests.IDOf(compiled), p.Object)
	require.Equal(t, map[string]string{homeID: code}, p.Builds, "a configuration push carries the pins forward")
	cid, err := h.built(testProject, testEnvironment, homeID)
	require.NoError(t, err)
	require.Equal(t, assetCID([]byte("built at "+code)), cid)
	return carried
}

// A CODE PUSH FOR AN ENVIRONMENT NOTHING PUBLISHES has nothing to pin its build in.
func TestACodePushForAnEnvironmentNothingPublishesFails(t *testing.T) {
	h := newWireHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		return out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("the artifact"))
	}
	h.ran(t, id)
	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, rec.status())
	require.Contains(t, rec.Reason, "prod runs nothing for what this push built to run in")
}

func TestAFailedBuildDoesNotMoveWhatADeploymentRuns(t *testing.T) {
	h := newWireHarness(t)
	h.runs(t, testProject, "prod")
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		if err := out.Asset(ctx, homeID, registry.Limits{}, strings.NewReader("half a build")); err != nil {
			return err
		}
		return errors.New("the toolchain fell over")
	}
	h.ran(t, id)

	record := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, record.status())
	require.NotEmpty(t, record.Assets, "what the failed run produced is still on the record")

	_, err := h.built(record.ProjectID, "prod", homeID)
	require.ErrorIs(t, err, errNotBuilt)
}
