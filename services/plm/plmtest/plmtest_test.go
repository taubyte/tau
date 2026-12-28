package plmtest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	plmclient "github.com/taubyte/tau/services/plm/client"
)

// maxRuns bounds the runs a test makes until the network carries one intact.
const maxRuns = 20

// The queue takes what it is told to, refuses the rest as plm does, and fails as a
// test says, each push kept with the deadline it came with.
func TestTheQueueTakesRefusesAndFails(t *testing.T) {
	for run := 1; run <= maxRuns; run++ {
		intact := false
		t.Run(fmt.Sprintf("run %d", run), func(t *testing.T) { intact = takesRefusesAndFails(t) })
		if intact || t.Failed() {
			return
		}
	}
	t.Fatalf("the network faulted each of %d runs", maxRuns)
}

// takesRefusesAndFails is one run, and whether the network carried it intact: a push
// whose answer it lost is sent again, and kept again.
func takesRefusesAndFails(t *testing.T) bool {
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	q := Serve(t, node)
	caller := servicetest.New(t, mn, node)
	builds := plmclient.New(caller).At(node.ID())
	t.Cleanup(func() { builds.Close() })
	before := mn.Faulted(caller.ID(), node.ID())
	enqueue := func(ctx context.Context, p *plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
		return rpctest.Again(t, func() ([]*plmv1.QueuedJob, error) { return builds.Enqueue(ctx, p) })
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pushed := Push{Repository: "github.com/acme/pay", Ref: "refs/heads/dev", Commit: "c1"}
	jobs, err := enqueue(ctx, push("refs/heads/dev", "c1"))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, JobOf(ProjectOf("github.com/acme/pay"), pushed), jobs[0].GetId())
	require.Equal(t, ProjectOf("github.com/acme/pay"), jobs[0].GetProjectId())
	require.False(t, q.Deadline().IsZero(), "the push came with its caller's deadline")

	// A REPOSITORY OF SEVERAL PROJECTS is a job for each; a push naming one is
	// queued for it alone.
	q.Belongs("github.com/acme/pay", "b", "a")
	jobs, err = enqueue(t.Context(), push("refs/heads/dev", "c1"))
	require.NoError(t, err)
	require.Equal(t, []string{JobOf("a", pushed), JobOf("b", pushed)}, []string{jobs[0].GetId(), jobs[1].GetId()})
	named := push("refs/heads/dev", "c1")
	named.ProjectId = "b"
	jobs, err = enqueue(t.Context(), named)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "b", jobs[0].GetProjectId())

	_, err = enqueue(t.Context(), push("refs/tags/v1", "c2"))
	require.NoError(t, err, "a tag is queued as a branch is")
	_, err = enqueue(t.Context(), push("refs/pull/1/head", "c2"))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.ErrorContains(t, err, `ref "refs/pull/1/head" `+ErrNotARef.Error())

	q.Fail(connect.NewError(connect.CodeResourceExhausted, errors.New("queue full")))
	_, err = enqueue(t.Context(), push("refs/heads/main", "c3"))
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	q.Fail(errors.New("broken"))
	_, err = enqueue(t.Context(), push("refs/heads/main", "c4"))
	require.ErrorContains(t, err, "broken")
	q.Fail(nil)
	_, err = enqueue(t.Context(), push("refs/heads/main", "c5"))
	require.NoError(t, err)
	kept := q.Pushes()
	require.GreaterOrEqual(t, len(kept), 8, "every push kept, taken or not")
	intact := mn.Faulted(caller.ID(), node.ID()) == before
	if intact {
		require.Len(t, kept, 8)
	}
	return intact
}

func push(ref, commit string) *plmv1.PushEvent {
	return &plmv1.PushEvent{RepositoryKey: "github.com/acme/pay", Ref: ref, CommitSha: commit}
}
