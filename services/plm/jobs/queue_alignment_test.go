package jobs

import (
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer/peertest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/plm/clients"
	"github.com/taubyte/tau/services/plm/descriptor"
	"github.com/taubyte/tau/services/plm/plmtest"
)

// queued is what a service handing plm a push is told, through the client it reaches
// plm with: a push of a ref plm builds is a job, and one of a ref it does not is
// refused, naming the ref.
func queued(t *testing.T, h host.Host, at libp2ppeer.ID) []string {
	t.Helper()
	pool, err := clients.NewPool(h, discovery.Static(at), descriptor.Protocol, 1)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	q, err := clients.Builds(pool)
	require.NoError(t, err)

	jobs, err := q.Enqueue(t.Context(), &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	_, refused := q.Enqueue(t.Context(), &plmv1.PushEvent{RepositoryKey: testRepo, Ref: "refs/heads/elsewhere", CommitSha: testCommit})
	return []string{
		fmt.Sprintf("taken as a job: %v", requireJobID(jobs[0].GetId()) == nil),
		fmt.Sprintf("refused: %s, naming it: %v", connect.CodeOf(refused), strings.Contains(refused.Error(), "refs/heads/elsewhere is not a ref this cloud builds")),
	}
}

// The queue mock tells a service handing plm a push what plm does.
func TestTheQueueMockAnswersAsPLMDoes(t *testing.T) {
	h := newWireHarness(t)
	want := queued(t, h.caller, h.in.ID())

	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	q := plmtest.Serve(t, node)
	q.Builds(testRef)
	caller := servicetest.New(t, mn, node)
	require.Equal(t, want, queued(t, caller.Host(), node.ID()))
	require.Equal(t, []plmtest.Push{{Repository: testRepo, Ref: testRef, Commit: testCommit}, {Repository: testRepo, Ref: "refs/heads/elsewhere", Commit: testCommit}}, q.Pushes())
}
