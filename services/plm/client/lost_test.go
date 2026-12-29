package client

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
)

// A RETRY WHOSE REFUSAL BROKE ON ITS WAY BACK IS SENT ONCE, being a write that carries
// no id: the pool moves past a peer that answered Unavailable, and a refusal whose body
// was lost on the way back is not one.
func TestARetryWhoseRefusalBrokeOnItsWayBackIsSentOnce(t *testing.T) {
	mn := newMocknet(t)
	var asked atomic.Int32
	refusing := func(string) error {
		asked.Add(1)
		return connect.NewError(connect.CodeAborted, errors.New("not now"))
	}
	first := serveBuild(t, mn, &fakeBuild{retry: refusing})
	second := serveBuild(t, mn, &fakeBuild{retry: refusing})
	lossy := rpctest.Lose(newHost(t, mn), Protocol)
	builds := buildsOver(t, lossy, first.ID(), second.ID())

	lossy.Next()
	err := builds.Retry(t.Context(), "job-1")
	require.True(t, rpc.Lost(err), "%v", err)
	require.NotEqual(t, connect.CodeUnavailable, connect.CodeOf(err), "a lost refusal is one the pool sends on: %v", err)
	require.NotErrorIs(t, err, ErrNoBackend)
	require.EqualValues(t, 1, asked.Load(), "a write carrying no id was sent again")
	require.Equal(t, 1, lossy.Lost())
}

// A WRITE CARRYING NO ID WHOSE ANSWER BROKE BEFORE ITS HEADERS IS SENT ONCE: the pool
// moves past a peer that answered Unavailable, and an answer lost before its headers
// came is not one, though connect alone would name it so.
func TestAWriteWhoseAnswerBrokeBeforeItsHeadersIsSentOnce(t *testing.T) {
	writes := map[string]func(*Builds, context.Context) error{
		"retry":  func(b *Builds, ctx context.Context) error { return b.Retry(ctx, "job-1") },
		"cancel": func(b *Builds, ctx context.Context) error { return b.Cancel(ctx, "job-1") },
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			mn := newMocknet(t)
			var asked atomic.Int32
			ran := func(string) error {
				asked.Add(1)
				return nil
			}
			first := serveBuild(t, mn, &fakeBuild{retry: ran, cancel: ran})
			second := serveBuild(t, mn, &fakeBuild{retry: ran, cancel: ran})
			lossy := rpctest.Lose(newHost(t, mn), Protocol)
			builds := buildsOver(t, lossy, first.ID(), second.ID())

			lossy.NextBeforeHeaders()
			err := write(builds, t.Context())
			require.True(t, rpc.Lost(err), "%v", err)
			require.NotEqual(t, connect.CodeUnavailable, connect.CodeOf(err), "a lost answer is one the pool sends on: %v", err)
			require.NotErrorIs(t, err, ErrNoBackend)
			require.EqualValues(t, 1, asked.Load(), "a write carrying no id was sent again")
			require.Equal(t, 1, lossy.Lost())
		})
	}
}

// queueing is a fake plm node's queue, keeping the commit of every push it was asked
// to queue.
type queueing struct {
	mu  sync.Mutex
	got []string
}

func (q *queueing) enqueue(push *plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.got = append(q.got, push.GetCommitSha())
	return []*plmv1.QueuedJob{{Id: "job-1", ProjectId: "project"}}, nil
}

func (q *queueing) commits() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.got...)
}

// A PUSH WHOSE ANSWER BROKE BEFORE ITS HEADERS IS ASKED AGAIN: plm names a push's jobs
// by what it pushed, so the push asked again queues the jobs it queued.
func TestAPushWhoseAnswerBrokeBeforeItsHeadersIsAskedAgain(t *testing.T) {
	mn := newMocknet(t)
	queue := &queueing{}
	node := serveBuild(t, mn, &fakeBuild{enqueue: queue.enqueue})
	lossy := rpctest.Lose(newHost(t, mn), Protocol)
	builds := buildsOver(t, lossy, node.ID())

	lossy.NextBeforeHeaders()
	jobs, err := builds.Enqueue(t.Context(), pushed())
	require.NoError(t, err, "a push whose answer was lost was not asked again")
	require.Len(t, jobs, 1)
	require.Equal(t, []string{"abc", "abc"}, queue.commits())
	require.Equal(t, 1, lossy.Lost())
}

// A READ WHOSE ANSWER BROKE BEFORE ITS HEADERS IS ASKED AGAIN AND ANSWERS, every id
// and every line emitted once: none came before the break.
func TestAReadWhoseAnswerBrokeBeforeItsHeadersIsAskedAgainAndAnswers(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		mn := newMocknet(t)
		var asked atomic.Int32
		node := serveBuild(t, mn, &fakeBuild{list: func(_ string, send func(*plmv1.JobRef) error) error {
			asked.Add(1)
			for _, id := range []string{"a", "b"} {
				if err := send(&plmv1.JobRef{Id: id}); err != nil {
					return err
				}
			}
			return nil
		}})
		lossy := rpctest.Lose(newHost(t, mn), Protocol)
		builds := buildsOver(t, lossy, node.ID())

		lossy.NextBeforeHeaders()
		var ids []string
		err := builds.List(t.Context(), "project", func(id string) error {
			ids = append(ids, id)
			return nil
		})
		require.NoError(t, err, "a list whose answer was lost was not asked again")
		require.Equal(t, []string{"a", "b"}, ids)
		require.EqualValues(t, 2, asked.Load())
		require.Equal(t, 1, lossy.Lost())
	})

	for _, snapshot := range []bool{false, true} {
		name := "follow"
		if snapshot {
			name = "snapshot"
		}
		t.Run(name, func(t *testing.T) {
			mn := newMocknet(t)
			var from []int64
			var mu sync.Mutex
			read := func(id string, offset int64, send func(*plmv1.Job_Event) error) error {
				mu.Lock()
				from = append(from, offset)
				mu.Unlock()
				return lines("cloning\ndone\n")(id, offset, send)
			}
			node := serveBuild(t, mn, &fakeBuild{follow: read, snapshot: read})
			lossy := rpctest.Lose(newHost(t, mn), Protocol)
			builds := buildsOver(t, lossy, node.ID())

			lossy.NextBeforeHeaders()
			var got string
			ask := builds.Follow
			if snapshot {
				ask = builds.Snapshot
			}
			end, err := ask(t.Context(), "job", 1, 0, said(&got))
			require.NoError(t, err, "a read whose answer was lost was not asked again")
			require.Equal(t, "cloning\ndone\n", got)
			require.Equal(t, int64(len("cloning\ndone\n")), end)
			mu.Lock()
			require.Equal(t, []int64{0, 0}, from, "the read asked again did not resume where the lost one began")
			mu.Unlock()
			require.Equal(t, 1, lossy.Lost())
		})
	}
}
