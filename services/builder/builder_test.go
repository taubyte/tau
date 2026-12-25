package builder

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// served is runs served on their own peer of a mocknet, and a builder client to them
// from another.
func served(t *testing.T, runs *Runs) builderclient.Builder {
	t.Helper()
	mn := peertest.Net(t)
	at := mn.Mock(t.Context())
	t.Cleanup(at.Close)
	from := mn.Mock(t.Context())
	t.Cleanup(from.Close)
	require.NoError(t, mn.LinkAll())
	listen, err := rpc.Listen(t.Context(), at.Host(), builderclient.Protocol, Handler(runs))
	require.NoError(t, err)
	t.Cleanup(func() { listen.Close() })
	builders := builderclient.New(from)
	t.Cleanup(func() { builders.Close() })
	c, err := builders.At(at.ID())
	require.NoError(t, err)
	return c
}

func TestABuilderServesItsRunsOverItsProtocol(t *testing.T) {
	store := &keeper{}
	runs := newTestRuns(t, keeps{resource: "QmResource", content: strings.NewReader("the artifact")}, store, Logs{})
	c := served(t, runs)

	planned, err := c.Plan(t.Context(), work("plan", ""))
	require.NoError(t, err)
	require.Empty(t, planned.GetError())
	_, err = c.Seal(t.Context(), sealing("plan", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)

	w := work("build", "prod")
	w.Prelude = "main feeds prod\n"
	running(t, runs, w)
	built, err := c.Build(t.Context(), w)
	require.NoError(t, err)
	require.Empty(t, built.GetError())
	require.Len(t, built.GetStored(), 1)

	following, err := c.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 1})
	require.NoError(t, err)
	first, err := following.Receive()
	require.NoError(t, err)
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, first.GetStatus(), "the first event was read ahead, and is the first handed over")
	said, err := following.Receive()
	require.NoError(t, err)
	require.Equal(t, "main feeds prod", said.GetMessage())
	published, err := following.Receive()
	require.NoError(t, err)
	require.Contains(t, published.GetMessage(), "prod published as revision 2")

	err = c.Cancel(t.Context(), &builderv1.Run{JobId: "build", Attempt: 1})
	require.ErrorIs(t, err, builderclient.ErrNotCancellable, "a run that has ended is past cancelling")
	require.ErrorContains(t, err, "job build's run has ended")
	require.NoError(t, c.Cancel(t.Context(), &builderv1.Run{JobId: "never", Attempt: 1}), "one that never came is turned away")
	sealed, err := c.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)
	require.NotEmpty(t, sealed.GetLog())
	last, err := following.Receive()
	require.NoError(t, err)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, last.GetStatus())
	_, err = following.Receive()
	require.ErrorIs(t, err, io.EOF)
	_, err = following.Receive()
	require.ErrorIs(t, err, io.EOF, "an ended follow stays ended")
	require.NoError(t, following.Close())
}

func TestWhatABuilderRefusesComesBackWithItsCode(t *testing.T) {
	build := newWaits()
	c := served(t, newTestRuns(t, build, nil, Logs{}))

	_, err := c.Follow(t.Context(), &plmv1.FollowRequest{JobId: "nothing", Attempt: 1})
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a run this builder holds no log of")
	_, err = c.Seal(t.Context(), sealing("nothing", plmv1.JobStatus_JobStatusSuccess))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	done := make(chan error, 1)
	go func() {
		_, err := c.Build(context.Background(), work("build", "prod"))
		done <- err
	}()
	<-build.started
	_, err = c.Plan(t.Context(), work("plan", ""))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "one run at a time")
	_, err = c.Build(t.Context(), work("again", "prod"))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	close(build.release)
	require.NoError(t, <-done)

	// A follow of an empty snapshot ends before its first event.
	snapshot, err := c.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 1, Snapshot: true, Offset: logSize(t, c, "build")})
	require.NoError(t, err)
	_, err = snapshot.Receive()
	require.ErrorIs(t, err, io.EOF)
	snapshot.Close()
}

// logSize is how far the run's log goes, read off its last event.
func logSize(t *testing.T, c builderclient.Builder, job string) int64 {
	t.Helper()
	snapshot, err := c.Follow(t.Context(), &plmv1.FollowRequest{JobId: job, Attempt: 1, Snapshot: true})
	require.NoError(t, err)
	defer snapshot.Close()
	var at int64
	for {
		ev, err := snapshot.Receive()
		if errors.Is(err, io.EOF) {
			return at
		}
		require.NoError(t, err)
		at = ev.GetOffset()
	}
}

func TestAFollowerThatLeavesLetsGoOfTheLog(t *testing.T) {
	build := &speaks{lines: make(chan string), started: make(chan struct{})}
	c := served(t, newTestRuns(t, build, nil, Logs{}))
	done := make(chan error, 1)
	go func() {
		_, err := c.Build(context.Background(), work("build", "prod"))
		done <- err
	}()
	<-build.started

	ctx, cancel := context.WithCancel(t.Context())
	following, err := c.Follow(ctx, &plmv1.FollowRequest{JobId: "build", Attempt: 1})
	require.NoError(t, err)
	cancel()
	for {
		if _, err := following.Receive(); err != nil {
			break
		}
	}
	close(build.lines)
	require.NoError(t, <-done)
}

func TestABuilderRefusesWhatItCannotBeStartedWith(t *testing.T) {
	mn := peertest.Net(t)
	_, err := New(lone(t, mn, map[string]any{"logs": map[string]any{"maxBytes": -1}}))
	require.Error(t, err)
}

func TestABuilderStartsServingAndClosesOnce(t *testing.T) {
	mn := peertest.Net(t)
	h := lone(t, mn, map[string]any{"domains": map[string]any{"trusted": true}, "logs": map[string]any{"dir": t.TempDir()}})
	r, err := New(h)
	require.NoError(t, err)
	require.NoError(t, r.Start(t.Context()))
	require.ErrorContains(t, r.Start(t.Context()), "already started")

	taken, err := New(h)
	require.NoError(t, err)
	require.Error(t, taken.Start(t.Context()), "the protocol is the first builder's on this peer until it lets go")
	require.NoError(t, taken.Close())
	require.NoError(t, r.Close())
}

func TestWorkCrossesTheWireWhole(t *testing.T) {
	w := builderclient.Work{JobID: "j", RepositoryKey: "github.com/acme/app", Ref: "refs/heads/main", CommitSHA: "c",
		Before: "b", ProjectID: "QmP", Attempt: 3, Environment: "prod", Prelude: "said", Configures: true}
	require.Equal(t, w, builderclient.WorkOf(w.Proto()))
}
