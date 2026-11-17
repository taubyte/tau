package plmtest

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer/peertest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/plm/clients"
	"github.com/taubyte/tau/services/plm/descriptor"
)

// The queue takes what it is told to, refuses the rest as plm does, and fails as a
// test says, each push kept with the deadline it came with.
func TestTheQueueTakesRefusesAndFails(t *testing.T) {
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	q := Serve(t, node)
	caller := servicetest.New(t, mn, node)
	pool, err := clients.NewPool(caller.Host(), discovery.Static(node.ID()), descriptor.Protocol, 1)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	builds, err := clients.Builds(pool)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pushed := Push{Repository: "github.com/acme/pay", Ref: "refs/heads/dev", Commit: "c1"}
	jobs, err := builds.Enqueue(ctx, push("refs/heads/dev", "c1"))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, JobOf(ProjectOf("github.com/acme/pay"), pushed), jobs[0].GetId())
	require.Equal(t, ProjectOf("github.com/acme/pay"), jobs[0].GetProjectId())
	require.False(t, q.Deadline().IsZero(), "the push came with its caller's deadline")

	// A REPOSITORY OF SEVERAL PROJECTS is a job for each; a push naming one is
	// queued for it alone.
	q.Belongs("github.com/acme/pay", "b", "a")
	jobs, err = builds.Enqueue(t.Context(), push("refs/heads/dev", "c1"))
	require.NoError(t, err)
	require.Equal(t, []string{JobOf("a", pushed), JobOf("b", pushed)}, []string{jobs[0].GetId(), jobs[1].GetId()})
	named := push("refs/heads/dev", "c1")
	named.ProjectId = "b"
	jobs, err = builds.Enqueue(t.Context(), named)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "b", jobs[0].GetProjectId())

	q.Builds("refs/heads/main")
	_, err = builds.Enqueue(t.Context(), push("refs/heads/dev", "c2"))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, "refs/heads/dev is not a ref this cloud builds")

	q.Fail(connect.NewError(connect.CodeResourceExhausted, errors.New("queue full")))
	_, err = builds.Enqueue(t.Context(), push("refs/heads/main", "c3"))
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	q.Fail(errors.New("broken"))
	_, err = builds.Enqueue(t.Context(), push("refs/heads/main", "c4"))
	require.ErrorContains(t, err, "broken")
	q.Fail(nil)
	_, err = builds.Enqueue(t.Context(), push("refs/heads/main", "c5"))
	require.NoError(t, err)
	require.Len(t, q.Pushes(), 7, "every push kept, taken or not")
}

func push(ref, commit string) *plmv1.PushEvent {
	return &plmv1.PushEvent{RepositoryKey: "github.com/acme/pay", Ref: ref, CommitSha: commit}
}
