package jobs

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// queueKeyRoot is the prefix every key pkg/queue writes lives under
// (pkg/queue/store.go: "queue/<name>/..."). A test in this package cannot
// name one of those keys — the keyspace is unexported — but it can name the
// root, which is all a gate needs.
const queueKeyRoot = "queue/"

// A job's event and the queue write paired with it. pkg/queue's Push dedups
// against a claimed item's index row and Ack deletes that row, so a push during a
// delivery followed by the ack would leave a job with no item. The window is a
// whole build.

func TestARetryBetweenACancelAndTheSettleOfTheRunItCancelledSurvives(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	d, err := h.work.Claim()
	require.NoError(t, err)

	building := make(chan struct{})
	release := make(chan struct{})
	h.builder.run = func(ctx context.Context, _ builderclient.Work, _ builderclient.Output) error {
		close(building)
		<-release
		// The cancel is what ended this build, and this is what a Builder that
		// honours its context returns.
		return ctx.Err()
	}

	ran := make(chan error, 1)
	go func() { ran <- h.run(context.Background(), d, h.builderID, h.onBuilder) }()
	<-building

	require.NoError(t, h.cancel(id), "the caller cancels the build")
	require.NoError(t, h.retry(id), "and then asks for it again: 202 Accepted")

	close(release)
	require.NoError(t, <-ran)

	rec := h.mustRecord(t, id)
	ready, claimed := depthOf(t, h.work)
	open := len(h.open(t, testRepo))
	t.Logf("status=%s reason=%q attempt=%d ready=%d claimed=%d openRows=%d",
		rec.status(), rec.Reason, rec.Attempt, ready, claimed, open)

	require.Equal(t, plmv1.JobStatus_JobStatusOpen, rec.status(),
		"the retry was accepted, so the job the caller sees must be open")
	require.NotEqual(t, context.Canceled.Error(), rec.Reason,
		"and must not carry the outcome of the build it cancelled")
	require.Equal(t, 1, ready+claimed,
		"a job a caller was told is queued must have an item")
	require.Equal(t, 1, open,
		"and a row reconcile can find, or nothing repairs it for VisibilityTimeout+BuildTimeout")

	// PROGRESS THE CALLER CAN SEE, not just a tidy pair of rows: the next cycle
	// claims the retried job and builds it.
	h.builder.run = nil
	require.True(t, h.mustStep(t))
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id))
	require.Len(t, h.builder.seen(), 2, "the retry is a second build, not the first one re-reported")
	require.Equal(t, testCommit, h.lastCommit(testProject, testRepo, testRef, testEnvironment))
}

func TestTheDropDecisionAndItsAckAreOneSection(t *testing.T) {
	ended := outcomes{}
	orders := everyOrder(t, func(t *testing.T, s *schedule) {
		store := newStore()
		watch := &needle{}
		h := newHarnessOver(t, watchedStore{fakeStore: store, watcher: watch}, store)
		id := h.planned(t, testRef, testCommit)

		d, err := h.work.Claim()
		require.NoError(t, err)
		require.NoError(t, h.cancel(id), "so this delivery is one to drop, not one to run")
		s.over(h)
		watch.arm()

		var ranErr, retryErr error
		s.start("claim", func(ctx context.Context) { ranErr = h.run(ctx, d, h.builderID, s.builder(h.onBuilder)) })
		s.start("retry", func(context.Context) { retryErr = h.retry(id) })
		s.drive(t)

		if !s.carried() {
			requireAnswered(t, ranErr)
			requireAnswered(t, retryErr)
			require.Empty(t, watch.outside(),
				"the ack carries out what the drop decision read, and must be made inside the section that read it")
			return
		}
		require.NoError(t, ranErr)
		require.NoError(t, retryErr, "the caller was told its retry was accepted")
		require.Empty(t, watch.outside(),
			"the ack carries out what the drop decision read, and must be made inside the section that read it")

		rec := h.mustRecord(t, id)
		ready, claimed := depthOf(t, h.work)
		open := len(h.open(t, testRepo))
		t.Logf("status=%s ready=%d claimed=%d openRows=%d builds=%d", rec.status(), ready, claimed, open, len(h.builder.seen()))

		if len(h.builder.seen()) > 0 {
			// The retry came first, so the delivery is the reopened job's to run.
			require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status())
			require.Len(t, h.builder.seen(), 1)
			require.Zero(t, ready+claimed)
			ended["ran"]++
			return
		}
		require.Equal(t, plmv1.JobStatus_JobStatusOpen, rec.status())
		require.Equal(t, 1, ready+claimed,
			"a reopened job must have an item, not wait out VisibilityTimeout+BuildTimeout")
		require.Equal(t, 1, open)
		ended["dropped"]++
	})
	t.Logf("%d orders: %v", orders, ended)
	ended.require(t, "dropped", "ran")
}

// needle is every read of the queue's own keys made with no section held, once
// armed: a queue write paired with an event is made inside the section that read
// the job.
type needle struct {
	mu    sync.Mutex
	armed bool
	loose []string
}

func (n *needle) arm() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.armed = true
}

func (n *needle) read(key string) {
	if !strings.HasPrefix(key, queueKeyRoot) || jobLock.Held() {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.armed {
		n.loose = append(n.loose, key)
	}
}

func (n *needle) wrote([]string) {}

func (n *needle) outside() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.loose
}
