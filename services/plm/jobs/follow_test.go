package jobs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/builder/buildertest"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// collector is a ServerStream's Send, which is all the handler uses. Each event it
// takes rings, so a test waits for what it expects rather than for a while.
type collector struct {
	mu      sync.Mutex
	events  []*plmv1.Job_Event
	fail    error
	changed chan struct{}
	// over is the follow sending here having returned.
	over bool
}

func (c *collector) send(ev *plmv1.Job_Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail != nil {
		return c.fail
	}
	c.events = append(c.events, proto.Clone(ev).(*plmv1.Job_Event))
	c.ring()
	return nil
}

// ring wakes a wait. Called holding mu.
func (c *collector) ring() {
	if c.changed != nil {
		close(c.changed)
		c.changed = nil
	}
}

// end is the follow sending here having returned, which ends every wait on it.
func (c *collector) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.over = true
	c.ring()
}

// waitFor blocks until what the collector holds satisfies ok, and is false if the
// follow sending here ends first, or lost closes: the run it reads was lost. The
// test's own deadline is the only other bound: a follow that never delivers is the
// failure.
func (c *collector) waitFor(ok func(*collector) bool, lost <-chan struct{}) bool {
	for {
		c.mu.Lock()
		if ok(c.locked()) {
			c.mu.Unlock()
			return true
		}
		if c.over {
			c.mu.Unlock()
			return false
		}
		if c.changed == nil {
			c.changed = make(chan struct{})
		}
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-changed:
		case <-lost:
			return false
		}
	}
}

// locked is the collector as ok reads it, under its lock.
func (c *collector) locked() *collector { return &collector{events: c.events} }

func (c *collector) waitText(want string, lost <-chan struct{}) bool {
	return c.waitFor(func(c *collector) bool { return c.textLocked() == want }, lost)
}

func (c *collector) waitStatus(want plmv1.JobStatus, lost <-chan struct{}) bool {
	return c.waitFor(func(c *collector) bool { return slices.Contains(c.statusesLocked(), want) }, lost)
}

// followed is a follow as its caller makes it: one the network cut short is sent
// again, from the offset of the last event it got.
func (h *harness) followed(ctx context.Context, req *plmv1.FollowRequest, out *collector) error {
	return rpctest.Sent(h.t, func() error {
		again := proto.Clone(req).(*plmv1.FollowRequest)
		again.Offset = max(again.GetOffset(), out.last())
		return h.follow(ctx, again, out.send)
	})
}

// following is followed in the background, its answer on the channel and the
// collector ended once it returns.
func (h *harness) following(ctx context.Context, req *plmv1.FollowRequest, out *collector) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- h.followed(ctx, req, out)
		out.end()
	}()
	return done
}

// text is the messages, each a line.
func (c *collector) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.textLocked()
}

func (c *collector) textLocked() string { return messagesOf(c.events) }

func (c *collector) statuses() []plmv1.JobStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusesLocked()
}

func (c *collector) statusesLocked() []plmv1.JobStatus { return statusesOf(c.events) }

func (c *collector) last() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.events) == 0 {
		return 0
	}
	return c.events[len(c.events)-1].GetOffset()
}

// after is the offset after the nth event.
func (c *collector) after(n int) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.events[n].GetOffset()
}

func messagesOf(evs []*plmv1.Job_Event) string {
	var out strings.Builder
	for _, ev := range evs {
		if m, ok := ev.GetKind().(*plmv1.Job_Event_Message); ok {
			out.WriteString(m.Message + "\n")
		}
	}
	return out.String()
}

func statusesOf(evs []*plmv1.Job_Event) []plmv1.JobStatus {
	var out []plmv1.JobStatus
	for _, ev := range evs {
		if st, ok := ev.GetKind().(*plmv1.Job_Event_Status); ok {
			out = append(out, st.Status)
		}
	}
	return out
}

// heldBuild is a build in the middle of its work: it has printed its first
// line and prints each line it is handed until it is finished.
type heldBuild struct {
	lines chan string
	once  sync.Once
	ended chan error
	// over closes once the step running the build has returned, which while the
	// build is held is the network having lost its run.
	over chan struct{}
	// faults is what the network had made when the build was handed out.
	faults uint64
}

func (b *heldBuild) say(line string) { b.lines <- line }

func (b *heldBuild) finish() { b.once.Do(func() { close(b.lines) }) }

// settled finishes the build and is whether its run settled job id. A run the
// network lost leaves the job claimed.
func (b *heldBuild) settled(t *testing.T, h *harness, id string) bool {
	t.Helper()
	b.finish()
	require.NoError(t, <-b.ended)
	rec := h.mustRecord(t, id)
	if rec.terminal() {
		return true
	}
	require.NotEqual(t, b.faults, h.net.faulted(), "the run of job %s was lost on a network that carried it intact", id)
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, rec.status(), "a run lost to its builder leaves job %s claimed", id)
	return false
}

// carried is whether the network has made no fault since the build was handed out.
func (b *heldBuild) carried(h *harness) bool { return b.faults == h.net.faulted() }

// ctx ends once the run's step has returned: a follow waiting on a run the network
// lost would otherwise wait for its claim to lapse.
func (b *heldBuild) ctx(t *testing.T) context.Context {
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	go func() {
		select {
		case <-b.over:
		case <-ctx.Done():
		}
		stop()
	}()
	return ctx
}

// hold starts job id's run and returns once it has printed first. It is false when
// the network lost the run before it began.
func hold(t *testing.T, h *harness, id, first string) (*heldBuild, bool) {
	t.Helper()
	b := &heldBuild{lines: make(chan string), ended: make(chan error, 1), over: make(chan struct{}), faults: h.net.faulted()}
	started := make(chan struct{}, 1)
	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, first)
		started <- struct{}{}
		for line := range b.lines {
			fmt.Fprint(out, line)
		}
		return nil
	}
	go func() {
		_, err := h.step(context.WithoutCancel(t.Context()))
		b.ended <- err
		close(b.over)
	}()
	t.Cleanup(b.finish)
	select {
	case <-started:
		return b, true
	case <-b.over:
		require.False(t, b.settled(t, h, id), "a build held is not settled before it starts")
		return b, false
	}
}

// snapshotOf is what id's log holds from `from`. It must come back while the
// build runs: a read that waited for the build would hang the test.
func snapshotOf(t *testing.T, h *harness, id string, from int64) *collector {
	t.Helper()
	var out collector
	require.NoError(t, h.followed(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1, Offset: from, Snapshot: true}, &out))
	return &out
}

// ask is one read of jobID's log at that run and offset, sent again as its caller
// would, and what it got.
func ask(t *testing.T, h *harness, jobID string, attempt int32, from int64, snapshot bool) (string, error) {
	t.Helper()
	var out collector
	err := h.followed(t.Context(), &plmv1.FollowRequest{JobId: jobID, Attempt: attempt, Offset: from, Snapshot: snapshot}, &out)
	return out.text(), err
}

func TestAFollowIsProxiedToTheBuilderWritingTheLog(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		b, ok := hold(t, h, id, "cloning\n")
		if !ok {
			return false
		}
		require.Equal(t, h.builderID.String(), h.mustRecord(t, id).Builder, "the record names where the run is")

		var out collector
		done := h.following(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1}, &out)
		if !out.waitText("cloning\n", b.over) {
			require.False(t, b.settled(t, h, id), "the follow ended while its run went on")
			return false
		}
		b.say("compiling\n")
		if !out.waitText("cloning\ncompiling\n", b.over) {
			require.False(t, b.settled(t, h, id), "the follow ended while its run went on")
			return false
		}

		if !b.settled(t, h, id) {
			return false
		}
		require.NoError(t, <-done, "the run sealed is a complete answer")
		require.Equal(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusClaimed, plmv1.JobStatus_JobStatusSuccess}, out.statuses())

		var whole collector
		stored := h.assets.events(t, h.mustRecord(t, id).Logs[stamp(1)])
		for _, ev := range stored {
			whole.send(ev)
		}
		require.Equal(t, whole.last(), out.last(), "the offset a resuming client sends back is carried per event")
		return true
	})
}

func TestFollowResumesAtAnOffset(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		b, ok := hold(t, h, id, "first\nsecond\n")
		if !ok {
			return false
		}
		defer b.finish()

		whole := snapshotOf(t, h, id, 0)
		rest := snapshotOf(t, h, id, whole.after(1))
		past := snapshotOf(t, h, id, whole.last())
		if !b.carried(h) {
			return false
		}
		require.Equal(t, "first\nsecond\n", whole.text())
		require.Equal(t, "second\n", rest.text())
		require.Empty(t, past.text(), "nothing has been written past that offset yet")
		return true
	})
}

func TestFollowRefusesABadRequestByName(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	for name, req := range map[string]*plmv1.FollowRequest{
		"no job":              {Attempt: 1},
		"not a job id":        {JobId: "not-a-job-id", Attempt: 1},
		"a negative offset":   {JobId: id, Attempt: 1, Offset: -1},
		"no run":              {JobId: id},
		"a run past the next": {JobId: id, Attempt: 3},
	} {
		err := h.follow(t.Context(), req, (&collector{}).send)
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
	}

	err := h.follow(t.Context(), &plmv1.FollowRequest{JobId: strings.Repeat("ab", 32), Attempt: 1}, (&collector{}).send)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "no such job")

	// An offset past the end of a log being written is the caller's arithmetic.
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		b, ok := hold(t, h, id, "cloning\n")
		if !ok {
			return false
		}
		defer b.finish()
		err := h.followed(b.ctx(t), &plmv1.FollowRequest{JobId: id, Attempt: 1, Offset: 4096}, &collector{})
		if !b.carried(h) {
			return false
		}
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		return true
	})
}

func TestFollowEndsWhenTheViewerGoesAway(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		b, ok := hold(t, h, id, "started\n")
		if !ok {
			return false
		}
		defer b.finish()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var out collector
		done := h.following(ctx, &plmv1.FollowRequest{JobId: id, Attempt: 1}, &out)
		if !out.waitText("started\n", b.over) {
			require.False(t, b.settled(t, h, id), "the follow ended while its run went on")
			return false
		}

		cancel()
		b.say("still going\n")
		require.NoError(t, <-done, "a viewer hanging up is not a failure of the build")
		return true
	})
}

func TestFollowStopsWhenItCannotSend(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		b, ok := hold(t, h, id, "output\n")
		if !ok {
			return false
		}
		defer b.finish()

		broken := &collector{fail: errors.New("client went away")}
		err := h.followed(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1}, broken)
		if !b.carried(h) {
			return false
		}
		require.ErrorContains(t, err, "client went away")
		return true
	})
}

func TestAFollowOfARunToComeSaysTheJobIsQueuedAndWaits(t *testing.T) {
	intact(t, aFollowOfARunToComeSaysTheJobIsQueuedAndWaits)
}

func aFollowOfARunToComeSaysTheJobIsQueuedAndWaits(t *testing.T) bool {
	h := newHarnessCfg(t, func(c *Config) { c.RecordReadInterval = time.Millisecond })
	id := h.planned(t, testRef, testCommit)

	var snap collector
	require.NoError(t, h.follow(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1, Snapshot: true}, snap.send))
	require.Equal(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusOpen}, snap.statuses(), "a snapshot of a run to come is the job queued")

	var out collector
	following := h.following(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1}, &out)
	require.True(t, out.waitStatus(plmv1.JobStatus_JobStatusOpen, nil), "the follow ended before it said the job is queued")

	b, ok := hold(t, h, id, "cloning\n")
	if !ok {
		return false
	}
	if !out.waitText("cloning\n", b.over) {
		require.False(t, b.settled(t, h, id), "the follow ended while its run went on")
		return false
	}
	if !b.settled(t, h, id) {
		return false
	}
	require.NoError(t, <-following)
	require.Equal(t, []plmv1.JobStatus{
		plmv1.JobStatus_JobStatusOpen, plmv1.JobStatus_JobStatusClaimed, plmv1.JobStatus_JobStatusSuccess,
	}, out.statuses())
	return true
}

func TestAWaitingFollowEndsWithAJobCancelledBeforeItRan(t *testing.T) {
	h := newHarnessCfg(t, func(c *Config) { c.RecordReadInterval = time.Millisecond })
	id := h.planned(t, testRef, testCommit)

	var out collector
	following := make(chan error, 1)
	go func() {
		following <- h.follow(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1}, out.send)
	}()
	out.waitStatus(plmv1.JobStatus_JobStatusOpen, nil)

	require.NoError(t, h.cancel(id))
	err := <-following
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, plmv1.JobStatus_JobStatusCancelled.String())

	ctx, stop := context.WithCancel(t.Context())
	stop()
	other := h.planned(t, testRef, strings.Repeat("2", 40))
	require.NoError(t, h.follow(ctx, &plmv1.FollowRequest{JobId: other, Attempt: 1}, (&collector{}).send),
		"a follow whose viewer left while it waited ends quietly")
}

func TestAnyNodeHoldingTheRecordAnswersAFollow(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		b, ok := hold(t, h, id, "cloning\n")
		if !ok {
			return false
		}
		defer b.finish()

		h.store.stepDown()
		got, err := ask(t, h, id, 1, 0, true)
		require.NoError(t, err, "a follower reads the record from its own replica and proxies as the leader would")
		h.store.stepUp()
		if !b.carried(h) {
			return false
		}
		require.Equal(t, "cloning\n", got)
		return true
	})
}

func TestAFollowOfABuilderThatCannotBeReachedIsUnavailable(t *testing.T) {
	h := newHarness(t)
	id := jobIDOf(t, testCommit)
	// A peer on no network this node is on.
	stranger := servicetest.New(t, peertest.Net(t)).ID()
	err := h.proxy(t.Context(), stranger.String(), &plmv1.FollowRequest{JobId: id, Attempt: 1}, (&collector{}).send)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	err = h.proxy(t.Context(), "not a peer id", &plmv1.FollowRequest{JobId: id, Attempt: 1}, (&collector{}).send)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

// stalls is a builder whose Follow is refused with err, or streams events that end
// with err.
type stalls struct {
	builderclient.Builder
	refuse error
	end    error
}

func (s stalls) Follow(context.Context, *plmv1.FollowRequest) (builderclient.Events, error) {
	if s.refuse != nil {
		return nil, s.refuse
	}
	return &endsWith{err: s.end}, nil
}

// endsWith is a log of one event, then err.
type endsWith struct {
	sent bool
	err  error
}

func (e *endsWith) Receive() (*plmv1.Job_Event, error) {
	if !e.sent {
		e.sent = true
		return &plmv1.Job_Event{Kind: &plmv1.Job_Event_Message{Message: "a line"}}, nil
	}
	return nil, e.err
}

func (e *endsWith) Close() error { return nil }

func TestABuilderThatFailsAFollowIsSaidSo(t *testing.T) {
	h := newHarness(t)
	for name, tc := range map[string]struct {
		builder stalls
		code    connect.Code
	}{
		"refused":         {stalls{refuse: errors.New("gone")}, connect.CodeUnavailable},
		"refused by name": {stalls{refuse: connect.NewError(connect.CodeInvalidArgument, errors.New("offset"))}, connect.CodeInvalidArgument},
		"cut short":       {stalls{end: errors.New("the stream broke")}, connect.CodeUnavailable},
	} {
		// A builder of its own on the network, which the follow is proxied to.
		in := h.net.instance(t)
		buildertest.Serve(t, in, tc.builder)
		id := in.ID()
		require.Eventually(t, func() bool { return slices.Contains(h.builders.Peers(), id) }, 10*time.Second, 10*time.Millisecond)
		follow := func() error {
			return h.proxy(t.Context(), id.String(), &plmv1.FollowRequest{JobId: jobIDOf(t, testCommit), Attempt: 1}, (&collector{}).send)
		}
		err := follow()
		if tc.code != connect.CodeUnavailable {
			// What the builder says by name, the network may lose first.
			err = rpctest.Sent(t, follow)
		}
		require.Equal(t, tc.code, connect.CodeOf(err), name)
	}
}

func TestAnEndedRunIsTheRecordsToSay(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		b, ok := hold(t, h, id, "cloning\n")
		if !ok || !b.settled(t, h, id) {
			return false
		}
		h.letGo(t)
		for _, snapshot := range []bool{false, true} {
			_, err := ask(t, h, id, 1, 0, snapshot)
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "ended, snapshot=%v", snapshot)
			require.ErrorContains(t, err, plmv1.JobStatus_JobStatusSuccess.String())
		}
		_, err := ask(t, h, id, 2, 0, false)
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "a finished job has no next run to wait for")

		h.records.garble(t, id)
		err = h.follow(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1}, (&collector{}).send)
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a record this node cannot read")
		return true
	})
}

func TestAResumeIsNeverAnotherRunsLog(t *testing.T) {
	intact(t, aResumeIsNeverAnotherRunsLog)
}

// aResumeIsNeverAnotherRunsLog needs the first run to be the job's first attempt:
// a run the network lost costs an attempt.
func aResumeIsNeverAnotherRunsLog(t *testing.T) bool {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "first run, line one\nfirst run, line two\n")
		return errors.New("the node went away")
	}
	h.ran(t, id)
	if h.mustRecord(t, id).Attempt != 1 {
		return false
	}
	first := h.assets.events(t, h.mustRecord(t, id).Logs[stamp(1)])
	read := first[1].GetOffset()

	require.NoError(t, h.retry(id))
	b, ok := hold(t, h, id, "second run, line one\nsecond run, line two\n")
	if !ok {
		return false
	}
	defer b.finish()
	require.Equal(t, uint32(2), h.mustRecord(t, id).Attempt)

	for _, snapshot := range []bool{false, true} {
		var out collector
		err := h.followed(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1, Offset: read, Snapshot: snapshot}, &out)
		require.Empty(t, out.text(), "snapshot=%v: the second run's events are not the rest of the first run's log", snapshot)
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "snapshot=%v", snapshot)
	}

	got, err := ask(t, h, id, 2, 0, true)
	require.NoError(t, err)
	if !b.carried(h) {
		return false
	}
	require.Equal(t, "second run, line one\nsecond run, line two\n", got)
	return true
}

func TestARunWhoseBuilderHasNotOpenedItsLogIsWaitedFor(t *testing.T) {
	h := newHarnessCfg(t, func(c *Config) { c.RecordReadInterval = time.Millisecond })
	id := h.planned(t, testRef, testCommit)
	rec := h.mustRecord(t, id)
	rec.Status, rec.Attempt, rec.Holder, rec.Builder = int32(plmv1.JobStatus_JobStatusClaimed), 1, h.host.ID().String(), h.builderID.String()
	h.plantRecord(t, rec)

	var out collector
	following := h.following(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1}, &out)
	require.True(t, out.waitStatus(plmv1.JobStatus_JobStatusOpen, nil), "the follow ended before it said the job is queued")

	_, err := h.onBuilder.Build(t.Context(), builderclient.Work{JobID: id, Attempt: 1, Environment: testEnvironment, ProjectID: "shop"})
	require.NoError(t, err)
	require.True(t, out.waitStatus(plmv1.JobStatus_JobStatusClaimed, nil), "the follow ended before it read the run's claim")
	_, err = h.onBuilder.Seal(t.Context(), &builderv1.Sealing{Run: &builderv1.Run{JobId: id, Attempt: 1}, Status: plmv1.JobStatus_JobStatusSuccess})
	require.NoError(t, err)
	require.NoError(t, <-following)
}

// storing holds the asset store's next Put until release is called, and closes
// reached once a publish is inside it.
func storing(t *testing.T, h *harness) (reached chan struct{}, release func()) {
	reached, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	t.Cleanup(release)
	h.assets.mu.Lock()
	h.assets.block = held
	h.assets.onPut = func() { close(reached) }
	h.assets.mu.Unlock()
	return reached, release
}

// lostBefore is a step that returned before what it was waited on: the network lost
// its run, which leaves job id claimed.
func lostBefore(t *testing.T, h *harness, id string, faults uint64, err error) bool {
	t.Helper()
	require.NoError(t, err)
	require.NotEqual(t, faults, h.net.faulted(), "the run of job %s was lost on a network that carried it intact", id)
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, id), "a run lost to its builder leaves job %s claimed", id)
	return false
}

func TestALogIsWholeWhileItIsHandedToTheStore(t *testing.T) {
	intact(t, aLogIsWholeWhileItIsHandedToTheStore)
}

func aLogIsWholeWhileItIsHandedToTheStore(t *testing.T) bool {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "cloning\ncompiling\n")
		return nil
	}
	reached, release := storing(t, h)
	faults := h.net.faulted()
	done := make(chan error, 1)
	go func() {
		_, err := h.step(context.WithoutCancel(t.Context()))
		done <- err
	}()
	select {
	case <-reached:
	case err := <-done:
		return lostBefore(t, h, id, faults, err)
	}
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id), "the record settles before its log is stored")

	for _, snapshot := range []bool{true, false} {
		var out collector
		require.NoError(t, h.followed(t.Context(), &plmv1.FollowRequest{JobId: id, Attempt: 1, Snapshot: snapshot}, &out), "snapshot=%v", snapshot)
		require.Equal(t, "cloning\ncompiling\n", out.text(), "snapshot=%v", snapshot)
		require.Equal(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusClaimed, plmv1.JobStatus_JobStatusSuccess}, out.statuses())
	}

	release()
	require.NoError(t, <-done)
	stored := h.assets.events(t, h.mustRecord(t, id).Logs[stamp(1)])
	require.Equal(t, "cloning\ncompiling\n", messagesOf(stored))
	h.letGo(t)
	_, err := ask(t, h, id, 1, 0, true)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "stored and named, and let go by the builder")
	return true
}

func TestACancelledRunsLogIsFollowedUntilItIsStored(t *testing.T) {
	intact(t, aCancelledRunsLogIsFollowedUntilItIsStored)
}

// aCancelledRunsLogIsFollowedUntilItIsStored needs the runs to be the job's first two
// attempts: a run the network lost costs an attempt.
func aCancelledRunsLogIsFollowedUntilItIsStored(t *testing.T) bool {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)
	h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "the first run\n")
		return errors.New("flaky")
	}
	h.ran(t, id)
	if h.mustRecord(t, id).Attempt != 1 {
		return false
	}
	require.NoError(t, h.retry(id))

	started := make(chan struct{}, 1)
	h.builder.run = func(ctx context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "the second run\n")
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}
	reached, release := storing(t, h)
	faults := h.net.faulted()
	done := make(chan error, 1)
	go func() {
		_, err := h.step(context.WithoutCancel(t.Context()))
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		return lostBefore(t, h, id, faults, err)
	}
	require.NoError(t, h.cancel(id))
	select {
	case <-reached:
	case err := <-done:
		// The run was lost, and the cancel ended the job: its log is nobody's to store.
		require.NoError(t, err)
		require.NotEqual(t, faults, h.net.faulted(), "the run was lost on a network that carried it intact")
		require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))
		return false
	}

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, rec.status())
	require.Equal(t, []string{stamp(1)}, slices.Sorted(maps.Keys(rec.Logs)), "the record does not name this run's log yet")

	var during []string
	for _, snapshot := range []bool{true, false} {
		got, err := ask(t, h, id, 2, 0, snapshot)
		require.NoError(t, err, "snapshot=%v", snapshot)
		require.True(t, strings.HasPrefix(got, "the second run\n"), "snapshot=%v: %q", snapshot, got)
		during = append(during, got)
	}

	release()
	require.NoError(t, <-done)
	stored := h.assets.events(t, h.mustRecord(t, id).Logs[stamp(2)])
	require.Equal(t, []string{messagesOf(stored), messagesOf(stored)}, during, "what was followed is what was stored")
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, statusesOf(stored)[len(statusesOf(stored))-1],
		"and the log ends with the job's cancel")
	h.letGo(t)
	_, err := ask(t, h, id, 2, 0, false)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	return true
}
