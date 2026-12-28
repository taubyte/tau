package jobs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	authmock "github.com/taubyte/tau/services/auth/mock"
)

// enqueue is a delivery of a push of one project, sent again while the answer says
// to, as its caller sends it.
func enqueue(t *testing.T, h *harness, key, ref, commit string) (string, error) {
	t.Helper()
	return h.delivered(t, &plmv1.PushEvent{RepositoryKey: key, Ref: ref, CommitSha: commit})
}

// answered is a delivery whose answer is the service's own: one that says to send it
// again is sent again while the network had a hand in it, until a delivery the
// network carried intact answers.
func answered(t *testing.T, h *harness, push *plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
	for {
		faults := h.net.faulted()
		jobs, err := h.enqueue(context.Background(), push)
		if faults == h.net.faulted() || !rpctest.SendAgain(err) {
			return jobs, err
		}
	}
}

// heldAtAuth is whether an answered delivery reached auth's gate. One answered first
// is one the network lost on its way, on a network that faulted at all: a fault made
// before the delivery outlasts it, in the doubt discovery keeps of a node after a cut.
func heldAtAuth(t *testing.T, h *harness, gate *authmock.Gate, done <-chan error) bool {
	t.Helper()
	select {
	case <-gate.Entered():
		return true
	case err := <-done:
		require.True(t, rpctest.SendAgain(err) && h.net.faulted() > 0, "the delivery was answered without reaching auth: %v", err)
		return false
	}
}

// answeredOne is answered for a push of one project.
func answeredOne(t *testing.T, h *harness, key, ref, commit string) (string, error) {
	jobs, err := answered(t, h, &plmv1.PushEvent{RepositoryKey: key, Ref: ref, CommitSha: commit})
	if err != nil {
		return "", err
	}
	require.Len(t, jobs, 1, "a push of one project is one job")
	return jobs[0].GetId(), nil
}

// delivers is h.enqueue sent again while the answer says to.
func delivers(t *testing.T, h *harness, push *plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
	t.Helper()
	return rpctest.Again(t, func() ([]*plmv1.QueuedJob, error) { return h.enqueue(t.Context(), push) })
}

func TestEnqueueWritesTheCreatedEventAndBothRowsInOneDelta(t *testing.T) {
	h := newHarness(t)

	var duringBatch int
	h.records.onBatch(func() {
		// Nothing of this job may be visible before the delta commits.
		duringBatch = len(h.rows(t))
	})

	id, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.NoError(t, err)
	require.Equal(t, 0, duringBatch, "no row may land before the one entry that writes them all")

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, rec.status())
	require.Equal(t, testRepo, rec.RepositoryKey)
	require.Equal(t, testRef, rec.Ref)
	require.Equal(t, testCommit, rec.CommitSHA)
	require.Equal(t, testProject, rec.ProjectID)
	require.Equal(t, h.clock.now().Unix(), rec.CreatedAt)
	require.Zero(t, rec.Attempt)

	require.Len(t, h.records.keys(t, projectRows(rec.ProjectID)), 1)
	require.Len(t, h.records.keys(t, openRows(testRepo)), 1)

	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 1, ready)
	require.Equal(t, 0, claimed)
}

func TestARedeliveredPushIsTheSameJob(t *testing.T) {
	h := newHarness(t)

	first, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.NoError(t, err)
	second, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.NoError(t, err)

	require.Equal(t, first, second)
	ready, _ := depthOf(t, h.work)
	require.Equal(t, 1, ready, "a redelivery must not make a second item")
	require.Len(t, h.records.keys(t, projectRows(testProject)), 1)
}

func TestARedeliveryOfAClaimedOrFinishedJobChangesNothing(t *testing.T) {
	for _, status := range []plmv1.JobStatus{
		plmv1.JobStatus_JobStatusClaimed,
		plmv1.JobStatus_JobStatusSuccess,
		plmv1.JobStatus_JobStatusFailed,
		plmv1.JobStatus_JobStatusCancelled,
	} {
		t.Run(status.String(), func(t *testing.T) {
			h := newHarness(t)
			id := h.push(t, testRef, testCommit)

			// Drain the item so a re-push would be visible.
			d, err := h.work.Claim()
			require.NoError(t, err)
			require.NoError(t, h.work.Ack(d))

			require.NoError(t, h.finishNow(t, id, status, ""))

			again, err := enqueue(t, h, testRepo, testRef, testCommit)
			require.NoError(t, err)
			require.Equal(t, id, again)

			ready, claimed := depthOf(t, h.work)
			require.Equal(t, 0, ready)
			require.Equal(t, 0, claimed)
		})
	}
}

func TestARedeliveryRepairsARecordWhosePushWasLost(t *testing.T) {
	h := newHarness(t)
	id := h.push(t, testRef, testCommit)

	// Lose the item without touching the record — the state a crash between the
	// two writes leaves behind.
	d, err := h.work.Claim()
	require.NoError(t, err)
	require.NoError(t, h.work.Ack(d))
	ready, _ := depthOf(t, h.work)
	require.Equal(t, 0, ready)

	again, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.NoError(t, err)
	require.Equal(t, id, again)

	ready, _ = depthOf(t, h.work)
	require.Equal(t, 1, ready, "an Open record with no item must be re-queued")
}

func TestEnqueueRefusesStrangerAuthoredNonsense(t *testing.T) {
	h := newHarness(t)

	type testCase struct{ key, ref, commit string }
	for name, tc := range map[string]testCase{
		"no repository":        {"", testRef, testCommit},
		"non-canonical key":    {"GitHub.com/Acme/Pay", testRef, testCommit},
		"key with a scheme":    {"https://github.com/acme/pay", testRef, testCommit},
		"a pull request's ref": {testRepo, "refs/pull/1/head", testCommit},
		"a climbing ref":       {testRepo, "refs/heads/../../x", testCommit},
		"an empty ref segment": {testRepo, "refs/heads/a//b", testCommit},
		"a bare branch name":   {testRepo, "main", testCommit},
		"a short sha":          {testRepo, testRef, strings.Repeat("a", 39)},
		"an uppercase sha":     {testRepo, testRef, strings.ToUpper(testCommit)},
		"no sha":               {testRepo, testRef, ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := enqueue(t, h, tc.key, tc.ref, tc.commit)
			require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		})
	}

	require.Empty(t, h.rows(t), "nothing refused may have written a row")
}

// WHICH REPOSITORIES BUILD IS DECIDED HERE, for every push whoever hands it over: a
// repository outside the tenancy is refused before anything is asked or written.
// Which refs build is the project's environment table's to say, so any branch or tag
// is queued.
func TestEnqueueHoldsThePushPolicy(t *testing.T) {
	t.Run("any branch or tag", func(t *testing.T) {
		h := newHarness(t)
		for _, ref := range []string{"refs/heads/feature/x", "refs/tags/v1.2.3"} {
			_, err := enqueue(t, h, testRepo, ref, testCommit)
			require.NoError(t, err, "%s is queued, for its plan to read what it feeds", ref)
		}
	})

	t.Run("a repository outside the tenancy", func(t *testing.T) {
		h := newHarnessCfg(t, func(c *Config) { c.Tenancy = []string{"github.com/someone-else"} })
		_, err := enqueue(t, h, testRepo, testRef, testCommit)
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		require.ErrorContains(t, err, testRepo+" is outside this cloud's tenancy")
		require.Empty(t, h.repos.asked(), "auth is not asked about a push refused by policy")
		require.Empty(t, h.rows(t))
	})

	t.Run("a repository inside the tenancy", func(t *testing.T) {
		h := newHarnessCfg(t, func(c *Config) { c.Tenancy = []string{"github.com/acme"} })
		_, err := enqueue(t, h, testRepo, testRef, testCommit)
		require.NoError(t, err)
	})
}

func TestEnqueueOnAFollowerIsUnavailable(t *testing.T) {
	h := newHarness(t)
	h.store.stepDown()

	_, err := answeredOne(t, h, testRepo, testRef, testCommit)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.Empty(t, h.repos.asked(), "a follower must not even ask auth")
}

func TestEnqueueOnALeaderThatCannotBarrierIsUnavailable(t *testing.T) {
	h := newHarness(t)
	h.store.failBarrier(errors.New("timed out"))

	_, err := answeredOne(t, h, testRepo, testRef, testCommit)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestASectionRefusesLeadershipItLostWhileItWaited(t *testing.T) {
	h := newHarness(t)
	id := h.push(t, testRef, testCommit)
	h.store.stepDown()

	found, err := h.resume(id)
	require.False(t, found)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestAPushForAnUnregisteredRepositoryIsRefusedBeforeAnythingIsQueued(t *testing.T) {
	h := newHarness(t)

	_, err := enqueue(t, h, "github.com/someone/else", testRef, testCommit)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	ready, _ := depthOf(t, h.work)
	require.Equal(t, 0, ready)
	require.Empty(t, h.rows(t))
}

func TestAnUnreachableAuthIsUnavailableRatherThanARefusal(t *testing.T) {
	h := newHarness(t)
	h.repos.fail(connect.NewError(connect.CodeUnavailable, errors.New("no peer answered")))

	_, err := answeredOne(t, h, testRepo, testRef, testCommit)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestAuthsOwnRefusalsArePassedThrough(t *testing.T) {
	for _, code := range []connect.Code{
		connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodePermissionDenied,
	} {
		t.Run(code.String(), func(t *testing.T) {
			h := newHarness(t)
			h.repos.fail(connect.NewError(code, errors.New("no")))

			_, err := enqueue(t, h, testRepo, testRef, testCommit)
			require.Equal(t, code, connect.CodeOf(err))
		})
	}
}

func TestARepositoryBelongingToNoProjectIsAFailedPrecondition(t *testing.T) {
	h := newHarness(t)
	h.repos.Unlink(testProject, testRepo)
	h.repos.Link("", testRepo)

	_, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

func TestAdmissionBoundsTheQueueAndTheRepository(t *testing.T) {
	t.Run("queue depth", func(t *testing.T) {
		h := newHarnessCfg(t, func(c *Config) { c.MaxQueueDepth = 1 })

		h.push(t, testRef, testCommit)
		_, err := enqueue(t, h, testRepo, "refs/heads/other", testCommit)
		require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	})

	// A QUEUE IT CANNOT COUNT ADMITS NOTHING: a failed listing read as an empty
	// queue would let every build past the bound.
	t.Run("a queue it cannot count", func(t *testing.T) {
		h := newHarnessCfg(t, func(c *Config) { c.MaxQueueDepth = 1 })

		h.push(t, testRef, testCommit)
		h.store.failKeys(errors.New("the disk failed partway through a scan"))
		_, err := enqueue(t, h, testRepo, "refs/heads/other", testCommit)
		require.ErrorContains(t, err, "the disk failed partway through a scan")
	})

	t.Run("open per repository", func(t *testing.T) {
		h := newHarnessCfg(t, func(c *Config) { c.MaxOpenPerRepo = 1 })

		h.push(t, testRef, testCommit)
		_, err := enqueue(t, h, testRepo, "refs/heads/other", testCommit)
		require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	})

	// The bound counts OUTSTANDING work, not history: a finished job's open row
	// is gone, so it does not hold a repository's slot forever.
	t.Run("a finished job frees the slot", func(t *testing.T) {
		h := newHarnessCfg(t, func(c *Config) { c.MaxOpenPerRepo = 1 })

		id := h.push(t, testRef, testCommit)
		require.NoError(t, h.finishNow(t, id, plmv1.JobStatus_JobStatusSuccess, ""))

		_, err := enqueue(t, h, testRepo, "refs/heads/other", testCommit)
		require.NoError(t, err)
	})
}

func TestAStoreThatRefusesTheWriteIsUnavailable(t *testing.T) {
	h := newHarness(t)
	h.records.failBatches(errors.New("the store is full"))

	_, err := answeredOne(t, h, testRepo, testRef, testCommit)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestAPushThatFailsAfterTheRecordIsReported(t *testing.T) {
	h := newHarness(t)

	// The created event goes to kvdb; refuse the queue's entry.
	h.store.failBatches(errors.New("log is full"))

	_, err := answeredOne(t, h, testRepo, testRef, testCommit)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))

	h.store.failBatches(nil)
	require.Len(t, h.records.keys(t, openRoot()), 1, "the job survives, for reconcile to find")
}

func TestACorruptRecordIsInternalRatherThanASecondJob(t *testing.T) {
	h := newHarness(t)
	key, _ := parseRepositoryKey(testRepo)
	id := jobID(testProject, key, testRef, testCommit)
	h.records.garble(t, id)

	_, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

func TestTheOnlyWritesAreOneEntrysRows(t *testing.T) {
	h := newHarness(t)
	id := h.push(t, testRef, testCommit)

	require.NoError(t, h.cancel(id))

	entries := h.records.entriesAbout(id)
	require.Len(t, entries, 2, "two deltas: created, then cancelled")
	events := h.records.keys(t, eventPrefix(id))
	require.Len(t, events, 2, "and each is one event of its own")
	opened := openRowsOf(testRepo, id) + strings.TrimPrefix(events[0], eventPrefix(id))

	require.Equal(t, []string{
		"set " + events[0],
		"set " + projectRow(testProject, id),
		"set " + opened,
	}, entries[0], "create composes the event, the project row and the open row")

	require.Equal(t, []string{
		"set " + events[1],
		"del " + opened,
		"set " + terminalRow(h.clock.now(), id),
	}, entries[1], "and a cancel the event, the open row removed and the retention row")
}

func TestTheRepairPushCanFailOnItsOwn(t *testing.T) {
	h := newHarness(t)
	id := h.push(t, testRef, testCommit)

	d, err := h.work.Claim()
	require.NoError(t, err)
	require.NoError(t, h.work.Ack(d))

	h.store.failBatches(errors.New("log is full"))

	_, err = answeredOne(t, h, testRepo, testRef, testCommit)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))
}

// The first delivery is sent again as its caller would, until one reaches auth and is
// held there. The network can still cut the held one short, and its caller sends it
// again past the gate: the deliveries then do not overlap, and the run is checked
// for what a redelivery promises and done again.
func TestARedeliveryThatOverlapsTheFirstDeliveryDoesNotBuildTwice(t *testing.T) {
	intact(t, aRedeliveryThatOverlapsTheFirstDeliveryDoesNotBuildTwice)
}

func aRedeliveryThatOverlapsTheFirstDeliveryDoesNotBuildTwice(t *testing.T) bool {
	h := newHarness(t)
	// The first ask of auth is held: the only place Enqueue waits on another node, so
	// a second delivery can run while the first is in flight.
	gate := h.repos.Hold()
	faults := h.net.faulted()

	type answer struct {
		id  string
		err error
	}
	overlapped := make(chan answer, 1)
	go func() {
		id, err := h.delivered(t, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
		overlapped <- answer{id, err}
	}()

	// The first delivery is now inside the round trip, past whatever it read.
	select {
	case <-gate.Entered():
	case got := <-overlapped:
		require.Fail(t, "the first delivery was answered without reaching auth", "%v", got.err)
	}

	id, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.NoError(t, err)
	h.ran(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))
	children := h.mustRecord(t, id).Children
	h.ran(t, children...)
	attempt := h.mustRecord(t, id).Attempt

	gate.Release()
	got := <-overlapped
	require.NoError(t, got.err)
	require.Equal(t, id, got.id, "both deliveries name one job")

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status(),
		"a finished job must not be reopened by a delivery that read the table before it finished")
	require.Equal(t, attempt, rec.Attempt, "the attempt counter must not be rewound")

	ready, claimed := depthOf(t, h.work)
	require.Zero(t, ready+claimed, "the overlapping delivery must not mint a second item")

	require.False(t, h.mustStep(t), "there is nothing left to claim")
	if faults != h.net.faulted() {
		return false
	}
	require.Equal(t, uint32(1), rec.Attempt)
	require.Len(t, h.builder.seen(), 1, "one push, one build")
	return true
}

// A DELIVERY THAT WAS AWAY decides on the job another node finished meanwhile:
// its section reads after the round trip, so the events that landed during it are
// what it decides on.
func TestACreateDecidesOnWhatLandedWhileItWasAway(t *testing.T) {
	intact(t, aCreateDecidesOnWhatLandedWhileItWasAway)
}

// aCreateDecidesOnWhatLandedWhileItWasAway needs the delivery held at auth to be the
// one that decides: one the network cut short there is sent again past the gate.
func aCreateDecidesOnWhatLandedWhileItWasAway(t *testing.T) bool {
	h := newHarness(t)
	// The first ask of auth is held: the only place Enqueue waits on another node, so
	// a second delivery can run while the first is in flight.
	gate := h.repos.Hold()

	key, ok := parseRepositoryKey(testRepo)
	require.True(t, ok)
	id := jobID(testProject, key, testRef, testCommit)

	done := make(chan error, 1)
	go func() {
		_, err := delivers(t, h, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
		done <- err
	}()
	select {
	case <-gate.Entered():
	case err := <-done:
		require.Fail(t, "the delivery was answered without reaching auth", "%v", err)
	}
	held := h.net.faulted()

	h.plantRecord(t, jobRecord{
		ID:            id,
		Status:        int32(plmv1.JobStatus_JobStatusSuccess),
		RepositoryKey: testRepo,
		Ref:           testRef,
		CommitSHA:     testCommit,
		ProjectID:     testProject,
		CreatedAt:     h.clock.now().Unix(),
		Attempt:       1,
	})

	gate.Release()
	require.NoError(t, <-done)
	if held != h.net.faulted() {
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id), "a finished job is not reopened")
		return false
	}

	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id),
		"a job another node finished must not be reopened by the delivery that was away")
	ready, claimed := depthOf(t, h.work)
	require.Zero(t, ready+claimed, "and it must not be queued here either")
	return true
}

// AND ONE THAT LANDS AFTER IT DECIDED is a second created, which the fold ignores:
// the other node's ending applies to the job this node created, and the item this
// node queued is dropped by begin, unbuilt.
func TestACreateThatRacedAnotherNodesIsOneJob(t *testing.T) {
	h := newHarness(t)
	id := h.push(t, testRef, testCommit)

	h.elsewhere(t, id, &plmv1.JobEvent{Kind: &plmv1.JobEvent_Created{Created: &plmv1.JobCreated{
		RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit, ProjectId: testProject,
	}}})
	h.elsewhere(t, id, &plmv1.JobEvent{Kind: &plmv1.JobEvent_Claimed{Claimed: &plmv1.JobClaimed{Attempt: 1}}})
	h.elsewhere(t, id, &plmv1.JobEvent{Kind: &plmv1.JobEvent_Settled{Settled: &plmv1.JobSettled{
		Attempt: 1, Status: plmv1.JobStatus_JobStatusSuccess,
	}}})
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))

	require.True(t, h.mustStep(t), "the item this node queued is claimed")
	require.Empty(t, h.builder.planned, "and dropped, since the job had ended")
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))
}

func TestASecondDeliveryCannotDecideWhileTheFirstIsWriting(t *testing.T) {
	h := newHarness(t)

	writing := make(chan struct{})
	trying := make(chan struct{})
	h.records.onBatch(func() {
		close(writing)
		select {
		case <-trying:
			// The second delivery is in enqueue. Give it time to read.
			time.Sleep(100 * time.Millisecond)
		case <-time.After(time.Second):
			t.Error("the second delivery never started")
		}
	})

	var (
		second    string
		secondErr error
		done      = make(chan struct{})
	)
	go func() {
		defer close(done)
		<-writing
		close(trying)
		second, secondErr = h.delivered(t, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
	}()

	first, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.NoError(t, err)
	<-done

	require.NoError(t, secondErr)
	require.Equal(t, first, second, "both deliveries name one job")
	require.Len(t, h.records.entriesAbout(first), 1, "two overlapping deliveries, one created event")

	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 1, ready, "and one item")
	require.Zero(t, claimed)
}

func TestWhatADeliveryFindsWhenItComesBackFromAuth(t *testing.T) {
	// A leadership flap during the round trip. The Batch would refuse it
	// anyway; refusing before it is what keeps the answer "ask somebody else"
	// rather than a store error.
	t.Run("leadership is gone", func(t *testing.T) {
		intact(t, func(t *testing.T) bool {
			h := newHarness(t)
			gate := h.repos.Hold()

			done := make(chan error, 1)
			go func() {
				_, err := answered(t, h, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
				done <- err
			}()

			if !heldAtAuth(t, h, gate, done) {
				return false
			}
			h.store.stepDown()
			gate.Release()

			require.Equal(t, connect.CodeUnavailable, connect.CodeOf(<-done))
			require.Empty(t, h.rows(t), "a follower writes nothing")
			return true
		})
	})

	// An event that will not decode is Internal on the way back for the same
	// reason it is on the way in: minting a second job over it would lose
	// whatever the first one was.
	t.Run("the job is there and will not decode", func(t *testing.T) {
		intact(t, func(t *testing.T) bool {
			h := newHarness(t)
			gate := h.repos.Hold()

			key, ok := parseRepositoryKey(testRepo)
			require.True(t, ok)

			done := make(chan error, 1)
			go func() {
				_, err := answered(t, h, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
				done <- err
			}()

			if !heldAtAuth(t, h, gate, done) {
				return false
			}
			h.records.garble(t, jobID(testProject, key, testRef, testCommit))
			gate.Release()

			require.Equal(t, connect.CodeInternal, connect.CodeOf(<-done))
			ready, _ := depthOf(t, h.work)
			require.Zero(t, ready)
			return true
		})
	})
}

// A REPOSITORY SEVERAL PROJECTS LINK is a job for each of a push, each its own
// project's: each plans and builds on its own, each diffs against its own last
// build, and a redelivery is still one job each.
func TestAPushToARepositorySeveralProjectsLinkIsAJobForEach(t *testing.T) {
	h := newHarness(t)
	const other = "project-b"
	h.repos.Link(other, testRepo)
	push := &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit}

	jobs, err := delivers(t, h, push)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	want := []string{other, testProject}
	slices.Sort(want)
	require.Equal(t, want, []string{jobs[0].GetProjectId(), jobs[1].GetProjectId()},
		"one job per project, in the order of their ids")
	require.NotEqual(t, jobs[0].GetId(), jobs[1].GetId())
	for _, job := range jobs {
		require.Equal(t, job.GetProjectId(), h.mustRecord(t, job.GetId()).ProjectID)
	}
	ready, _ := depthOf(t, h.work)
	require.Equal(t, 2, ready)

	again, err := delivers(t, h, push)
	require.NoError(t, err)
	require.Equal(t, jobs, again, "a redelivery is the same job for each project")
	ready, _ = depthOf(t, h.work)
	require.Equal(t, 2, ready)

	built := func(commit string) map[string]string {
		before := len(h.builder.seen())
		h.clock.advance(time.Second)
		// Each project's plan, then its environment's build.
		h.drained(t)
		out := map[string]string{}
		for _, w := range h.builder.seen()[before:] {
			require.Equal(t, commit, w.CommitSHA)
			out[w.ProjectID] = w.Before
		}
		return out
	}
	require.Equal(t, map[string]string{other: "", testProject: ""}, built(testCommit))
	require.Equal(t, testCommit, h.lastCommit(testProject, testRepo, testRef, testEnvironment))
	require.Equal(t, testCommit, h.lastCommit(other, testRepo, testRef, testEnvironment))

	next := "89abcdef0123456789abcdef0123456789abcdef"
	_, err = delivers(t, h, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: next})
	require.NoError(t, err)
	require.Equal(t, map[string]string{other: testCommit, testProject: testCommit}, built(next),
		"each project's build diffs against its own last")
}

func TestAPushNamingAProjectIsQueuedForItAlone(t *testing.T) {
	h := newHarness(t)
	h.repos.Link("project-b", testRepo)

	jobs, err := delivers(t, h, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit, ProjectId: "project-b"})
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "project-b", jobs[0].GetProjectId())
	ready, _ := depthOf(t, h.work)
	require.Equal(t, 1, ready)

	_, err = delivers(t, h, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit, ProjectId: "project-c"})
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, `not linked to project "project-c"`)
}

// A PROJECT LINKED SINCE THE FIRST DELIVERY is owed its job by a redelivery, which
// therefore asks auth again; the job the first made is the same one.
func TestARedeliveryQueuesAProjectLinkedSinceTheFirst(t *testing.T) {
	h := newHarness(t)
	first, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.NoError(t, err)

	h.repos.Link("project-b", testRepo)
	jobs, err := delivers(t, h, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	i := slices.IndexFunc(jobs, func(j *plmv1.QueuedJob) bool { return j.GetProjectId() == testProject })
	require.NotEqual(t, -1, i)
	require.Equal(t, first, jobs[i].GetId(), "the first project's job is the one the first delivery made")
	ready, _ := depthOf(t, h.work)
	require.Equal(t, 2, ready)
}

// A PUSH IT HAS FOR EVERY PROJECT is answered whatever the queue holds; one owing a
// project a new job meets the bound.
func TestAFullQueueStillAnswersAPushItHasForEveryProject(t *testing.T) {
	h := newHarnessCfg(t, func(c *Config) { c.MaxQueueDepth = 1 })
	id := h.push(t, testRef, testCommit)

	again, err := enqueue(t, h, testRepo, testRef, testCommit)
	require.NoError(t, err)
	require.Equal(t, id, again)

	h.repos.Link("project-b", testRepo)
	_, err = delivers(t, h, &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
}
