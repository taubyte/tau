package jobs

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	plmclient "github.com/taubyte/tau/services/plm/client"
	"github.com/taubyte/tau/services/plm/plmtest"
)

// queued is what a service handing plm a push is told, through the client it reaches
// plm with: a push of a branch or a tag is a job, and one of a ref that is neither is
// refused, naming the ref.
func queued(t *testing.T, n taupeer.Node, at libp2ppeer.ID) []string {
	t.Helper()
	q := plmclient.New(n).At(at)
	t.Cleanup(func() { q.Close() })

	var out []string
	enqueue := func(ref string) ([]*plmv1.QueuedJob, error) {
		return rpctest.Again(t, func() ([]*plmv1.QueuedJob, error) {
			return q.Enqueue(t.Context(), &plmv1.PushEvent{RepositoryKey: testRepo, Ref: ref, CommitSha: testCommit})
		})
	}
	for _, ref := range []string{testRef, "refs/tags/v1"} {
		jobs, err := enqueue(ref)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		out = append(out, fmt.Sprintf("%s taken as a job: %v", ref, requireJobID(jobs[0].GetId()) == nil))
	}
	_, refused := enqueue("refs/pull/1/head")
	return append(out, fmt.Sprintf("refused: %s, naming it: %v", connect.CodeOf(refused),
		strings.Contains(refused.Error(), `ref "refs/pull/1/head" is neither a branch nor a tag this service will build`)))
}

// The queue mock tells a service handing plm a push what plm does.
func TestTheQueueMockAnswersAsPLMDoes(t *testing.T) {
	h := newWireHarness(t)
	want := queued(t, h.caller, h.in.ID())

	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	q := plmtest.Serve(t, node)
	caller := servicetest.New(t, mn, node)
	require.Equal(t, want, queued(t, caller, node.ID()))
	pushes := q.Pushes()
	if mn.Faulted(caller.ID(), node.ID()) > 0 {
		// A push whose answer the network lost is sent again, and the mock is handed
		// it twice in a row.
		pushes = slices.Compact(pushes)
	}
	require.Equal(t, []plmtest.Push{
		{Repository: testRepo, Ref: testRef, Commit: testCommit},
		{Repository: testRepo, Ref: "refs/tags/v1", Commit: testCommit},
		{Repository: testRepo, Ref: "refs/pull/1/head", Commit: testCommit},
	}, pushes)
}
