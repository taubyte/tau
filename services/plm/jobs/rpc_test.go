package jobs

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
	builderclient "github.com/taubyte/tau/services/builder/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
)

// recordingAuthorizer captures what the handler resolved the caller to, which
// is the fact this file exists to prove.
type recordingAuthorizer struct {
	seen   []peer.ID
	acts   []Action
	subs   []string
	deny   Action
	denyOn bool
}

func (r *recordingAuthorizer) Allow(_ context.Context, caller peer.ID, act Action, subject string) error {
	r.seen = append(r.seen, caller)
	r.acts = append(r.acts, act)
	r.subs = append(r.subs, subject)
	if r.denyOn && act == r.deny {
		return errPermissionDenied("peer %s may not %s", caller, act)
	}
	return nil
}

// wireHarness is a running server on one mocknet host reached from another over
// the real transport, the only way to get a real caller identity and to exercise
// the streamed List.
type wireHarness struct {
	*harness
	authorizer *recordingAuthorizer
	caller     taupeer.Node
	Queue      plmv1connect.QueueServiceClient
	Jobs       plmv1connect.JobServiceClient
}

func newWireHarness(t *testing.T, opts ...option) *wireHarness {
	t.Helper()

	n := newNetwork(t)
	repos := newRepositories(testRepo)
	n.linking(t, repos)
	n.manifesting(t)
	store := newStore()
	clock := newClock()
	assets := newAssets()
	on := newRig(t, n, clock, assets)
	on.serve(t)

	records := newRecords(t)
	s, in, err := n.server(t, Config{}, append([]option{withClock(clock.now), withStore(store), withRecords(records)}, opts...)...)
	require.NoError(t, err)
	authorizer := &recordingAuthorizer{}
	s.authz = authorizer
	// LISTENING AND NOT CLAIMING: a test here steps the claim loop itself.
	require.NoError(t, s.listen(t.Context()))
	t.Cleanup(func() { s.Close() })

	caller := n.instance(t)
	c, err := rpc.NewClient(caller.Host(), in.ID(), plmclient.Protocol)
	require.NoError(t, err)
	t.Cleanup(c.Close)

	return &wireHarness{
		harness: &harness{
			server: s, t: t, store: store, records: records, repos: repos, manifests: n.published(t, in), clock: clock, host: in.Host(), net: n, in: in,
			builder: on.build, onBuilder: on.runs, builderID: on.at, assets: assets, logDir: on.logDir,
		},
		authorizer: authorizer,
		caller:     caller,
		Queue:      plmv1connect.NewQueueServiceClient(c.HTTP(), c.URL()),
		Jobs:       plmv1connect.NewJobServiceClient(c.HTTP(), c.URL()),
	}
}

// listed is the ids a List of project streams, the call sent again while its answer
// says to.
func (h *wireHarness) listed(t *testing.T, project string) ([]string, error) {
	return rpctest.Again(t, func() ([]string, error) {
		stream, err := h.Jobs.List(t.Context(), connect.NewRequest(&plmv1.ProjectRef{Id: project}))
		if err != nil {
			return nil, err
		}
		defer stream.Close()
		var listed []string
		for stream.Receive() {
			listed = append(listed, stream.Msg().GetId())
		}
		return listed, stream.Err()
	})
}

// A retry sent again, the answer to the first lost after it reopened the job, finds
// the job open and refuses it as not finished: the job is reopened once either way.
func TestEveryRPCOverTheWireAuthorizesOnTheCallingPeer(t *testing.T) {
	intact(t, everyRPCOverTheWireAuthorizesOnTheCallingPeer)
}

func everyRPCOverTheWireAuthorizesOnTheCallingPeer(t *testing.T) bool {
	h := newWireHarness(t)
	faults := h.net.faulted()

	ref, err := rpctest.Again(t, func() (*connect.Response[plmv1.Queued], error) {
		return h.Queue.Enqueue(t.Context(), connect.NewRequest(&plmv1.PushEvent{
			RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit,
		}))
	})
	require.NoError(t, err)
	require.Len(t, ref.Msg.GetJobs(), 1)
	id := ref.Msg.GetJobs()[0].GetId()
	require.Equal(t, testProject, ref.Msg.GetJobs()[0].GetProjectId())
	require.NoError(t, requireJobID(id))

	job, err := rpctest.Again(t, func() (*connect.Response[plmv1.Job], error) {
		return h.Jobs.Get(t.Context(), connect.NewRequest(&plmv1.JobRef{Id: id}))
	})
	require.NoError(t, err)
	require.Equal(t, testRepo, job.Msg.GetRepositoryKey())

	listed, err := h.listed(t, testProject)
	require.NoError(t, err)
	require.Equal(t, []string{id}, listed)

	require.NoError(t, rpctest.Sent(t, func() error {
		_, err := h.Jobs.Cancel(t.Context(), connect.NewRequest(&plmv1.JobRef{Id: id}))
		return err
	}))
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, h.status(t, id))

	err = rpctest.Sent(t, func() error {
		_, err := h.Jobs.Retry(t.Context(), connect.NewRequest(&plmv1.JobRef{Id: id}))
		return err
	})
	if faults != h.net.faulted() {
		if err != nil {
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
		}
		require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))
		for _, seen := range h.authorizer.seen {
			require.Equal(t, h.caller.ID(), seen, "the handler must authorize on the calling host's own peer id")
		}
		return false
	}
	require.NoError(t, err)
	require.Equal(t, plmv1.JobStatus_JobStatusOpen, h.status(t, id))

	require.Equal(t, []Action{ActEnqueue, ActRead, ActRead, ActCancel, ActRetry}, h.authorizer.acts)
	require.Equal(t, []string{testRepo, id, testProject, id, id}, h.authorizer.subs)
	for _, seen := range h.authorizer.seen {
		require.Equal(t, h.caller.ID(), seen,
			"the handler must authorize on the calling host's own peer id")
	}
	require.NotEqual(t, h.host.ID(), h.caller.ID())
	return true
}

func TestADeniedCallerIsRefusedOnEveryRPC(t *testing.T) {
	type testCase struct {
		act  Action
		call func(*wireHarness, string) error
	}
	for _, tc := range []testCase{
		{ActEnqueue, func(h *wireHarness, _ string) error {
			_, err := h.Queue.Enqueue(context.Background(), connect.NewRequest(&plmv1.PushEvent{
				RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit,
			}))
			return err
		}},
		{ActRead, func(h *wireHarness, id string) error {
			_, err := h.Jobs.Get(context.Background(), connect.NewRequest(&plmv1.JobRef{Id: id}))
			return err
		}},
		{ActCancel, func(h *wireHarness, id string) error {
			_, err := h.Jobs.Cancel(context.Background(), connect.NewRequest(&plmv1.JobRef{Id: id}))
			return err
		}},
		{ActRetry, func(h *wireHarness, id string) error {
			_, err := h.Jobs.Retry(context.Background(), connect.NewRequest(&plmv1.JobRef{Id: id}))
			return err
		}},
	} {
		t.Run(tc.act.String(), func(t *testing.T) {
			h := newWireHarness(t)
			id := h.planned(t, testRef, testCommit)

			h.authorizer.deny, h.authorizer.denyOn = tc.act, true
			err := rpctest.Sent(t, func() error { return tc.call(h, id) })
			require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		})
	}

	t.Run("list", func(t *testing.T) {
		h := newWireHarness(t)
		h.planned(t, testRef, testCommit)
		h.authorizer.deny, h.authorizer.denyOn = ActRead, true

		listed, err := h.listed(t, "p")
		require.Empty(t, listed)
		require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	})
}

// The follower's Unavailable is the service's own answer only on a call the network
// carried intact: a call the network had a hand in is sent again until one is.
func TestAFollowerAnswersUnavailableOverTheWire(t *testing.T) {
	h := newWireHarness(t)
	h.store.stepDown()

	for {
		faults := h.net.faulted()
		_, err := h.Queue.Enqueue(t.Context(), connect.NewRequest(&plmv1.PushEvent{
			RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit,
		}))
		if faults != h.net.faulted() && rpctest.SendAgain(err) {
			continue
		}
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
		return
	}
}

func TestAnUnknownJobIsNotFoundOverEveryJobRPC(t *testing.T) {
	h := newWireHarness(t)

	err := rpctest.Sent(t, func() error {
		_, err := h.Jobs.Get(t.Context(), connect.NewRequest(&plmv1.JobRef{Id: unknownJobID}))
		return err
	})
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	err = rpctest.Sent(t, func() error {
		_, err := h.Jobs.Cancel(t.Context(), connect.NewRequest(&plmv1.JobRef{Id: unknownJobID}))
		return err
	})
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	err = rpctest.Sent(t, func() error {
		_, err := h.Jobs.Retry(t.Context(), connect.NewRequest(&plmv1.JobRef{Id: unknownJobID}))
		return err
	})
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// A follow is checked event by event only on a network that carried the run and the
// follow intact: one the network had a hand in is run again.
func TestASnapshotEndsOverTheWireWhileAFollowStaysOpen(t *testing.T) {
	intact(t, aSnapshotEndsOverTheWireWhileAFollowStaysOpen)
}

func aSnapshotEndsOverTheWireWhileAFollowStaysOpen(t *testing.T) bool {
	h := newWireHarness(t)
	started, lines := make(chan struct{}), make(chan string)
	h.builder.mu.Lock()
	h.builder.run = func(ctx context.Context, _ builderclient.Work, out builderclient.Output) error {
		fmt.Fprint(out, "cloning\n")
		close(started)
		for {
			select {
			case line, more := <-lines:
				if !more {
					return nil
				}
				fmt.Fprint(out, line)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	h.builder.mu.Unlock()
	var once sync.Once
	finish := func() { once.Do(func() { close(lines) }) }
	t.Cleanup(finish)

	id := h.planned(t, testRef, testCommit)
	faults := h.net.faulted()
	stepped := make(chan struct{})
	go func() {
		defer close(stepped)
		h.step(context.WithoutCancel(t.Context()))
	}()
	select {
	case <-started:
	case <-stepped:
		require.NotEqual(t, faults, h.net.faulted(), "a run the network carried starts its build")
		return false
	case <-time.After(10 * time.Second):
		t.Fatal("the build never started")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	soFar, err := rpctest.Again(t, func() ([]*plmv1.Job_Event, error) {
		snapshot, err := h.Jobs.Follow(ctx, connect.NewRequest(&plmv1.FollowRequest{JobId: id, Attempt: 1, Snapshot: true}))
		if err != nil {
			return nil, err
		}
		defer snapshot.Close()
		var soFar []*plmv1.Job_Event
		for snapshot.Receive() {
			soFar = append(soFar, snapshot.Msg())
		}
		return soFar, snapshot.Err()
	})
	require.NoError(t, err, "a snapshot that waited for the build would have run into the deadline")
	// A run the network lost after it started leaves the job claimed with no log on
	// its builder: what is so far is that the job waits for its next run.
	if len(soFar) == 1 && waitsForARun(soFar[0]) && faults != h.net.faulted() {
		return false
	}
	require.Equal(t, "cloning\n", messagesOf(soFar))

	follow, err := h.Jobs.Follow(ctx, connect.NewRequest(&plmv1.FollowRequest{JobId: id, Attempt: 1}))
	if faults != h.net.faulted() && rpctest.SendAgain(err) {
		return false
	}
	require.NoError(t, err)
	defer follow.Close()
	// next is the follow's next event, or nil where the network cut it short.
	next := func() *plmv1.Job_Event {
		t.Helper()
		if follow.Receive() {
			return follow.Msg()
		}
		require.True(t, rpctest.SendAgain(follow.Err()), "%v", follow.Err())
		require.NotEqual(t, faults, h.net.faulted(), "only the network cuts a follow short")
		return nil
	}
	ev := next()
	if ev == nil {
		return false
	}
	// The same, and the follow waits for the run after the claim lapses.
	if waitsForARun(ev) && faults != h.net.faulted() {
		return false
	}
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, ev.GetStatus())
	if ev = next(); ev == nil {
		return false
	}
	require.Equal(t, "cloning", ev.GetMessage())

	lines <- "compiling\n"
	if ev = next(); ev == nil {
		return false
	}
	require.Equal(t, "compiling", ev.GetMessage())

	finish()
	if ev = next(); ev == nil {
		return false
	}
	<-stepped
	if faults != h.net.faulted() {
		return false
	}
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, ev.GetStatus(), "the last event is how the run left the job")
	require.False(t, follow.Receive())
	require.NoError(t, follow.Err(), "the build ending is the end of the follow, not a failure of it")
	return true
}

// waitsForARun is a follow's event that the job is open: no run of it is on a
// builder.
func waitsForARun(ev *plmv1.Job_Event) bool {
	status, ok := ev.GetKind().(*plmv1.Job_Event_Status)
	return ok && status.Status == plmv1.JobStatus_JobStatusOpen
}
