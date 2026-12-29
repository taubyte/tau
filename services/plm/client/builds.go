package client

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
)

// Builds is plm's jobs on other nodes: plm.proto's RPCs through a pool. A follower
// answers Unavailable and Pool.Do walks to the next peer; only when every peer says
// so does ErrNoBackend come back.
type Builds struct {
	pool  *Pool
	retry rpc.Retry
}

// Close drops every stream held.
func (c *Builds) Close() error {
	c.pool.Close()
	return nil
}

// pushes are Enqueue's calls as Retry.Repeat asks them: plm names a push's jobs by
// what it pushed, so one asked again queues nothing twice, and one whose answer was
// lost is asked again. Pool.Do already walks past a peer that is unreached or
// answers Unavailable.
type pushes struct{}

func (pushes) Again(err error) bool { return rpc.Lost(err) }

// Enqueue records a verified push and returns the job of each project it was queued
// for, for operators; webhook.go keeps them out of the response body.
func (c *Builds) Enqueue(ctx context.Context, push *plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
	var jobs []*plmv1.QueuedJob
	err := c.retry.Repeat(ctx, pushes{}, func(ctx context.Context) error {
		return c.pool.Do(ctx, func(client *rpc.Client) error {
			queue := plmv1connect.NewQueueServiceClient(client.HTTP(), client.URL(), codec.Option())
			resp, err := queue.Enqueue(ctx, connect.NewRequest(push))
			if err != nil {
				return err
			}
			jobs = resp.Msg.GetJobs()
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, connect.NewError(connect.CodeInternal, errors.New("build: a plm node queued no job"))
	}
	for _, job := range jobs {
		if job.GetId() == "" || job.GetProjectId() == "" {
			return nil, connect.NewError(connect.CodeInternal, errors.New("build: a plm node queued a job with no id or no project"))
		}
	}
	return jobs, nil
}

// Get reads one job record, asked again when its answer was lost. Pool.Do already
// walks past a peer that is unreached or answers Unavailable, and every peer
// answering so is the caller's to settle.
func (c *Builds) Get(ctx context.Context, jobID string) (*plmv1.Job, error) {
	var job *plmv1.Job
	err := c.retry.Repeat(ctx, rpc.LostReads{}, func(ctx context.Context) error {
		return c.pool.Do(ctx, func(client *rpc.Client) error {
			jobs := plmv1connect.NewJobServiceClient(client.HTTP(), client.URL(), codec.Option())
			resp, err := jobs.Get(ctx, connect.NewRequest(&plmv1.JobRef{Id: jobID}))
			if err != nil {
				return err
			}
			job = resp.Msg
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

// List hands each of a project's job ids to emit, asked again when its answer was
// lost before any id came. A consumed stream cannot be retried on another peer
// without repeating ids, so once anything was emitted a failure loses its
// Unavailable code and stops the walk.
func (c *Builds) List(ctx context.Context, projectID string, emit func(jobID string) error) error {
	if emit == nil {
		return connect.NewError(connect.CodeInternal, errors.New("build: list needs somewhere to put the ids"))
	}

	var sent int
	return c.retry.Repeat(ctx, rpc.LostReads{}, func(ctx context.Context) error {
		return c.pool.Do(ctx, func(client *rpc.Client) error {
			jobs := plmv1connect.NewJobServiceClient(client.HTTP(), client.URL(), codec.Option())
			stream, err := jobs.List(ctx, connect.NewRequest(&plmv1.ProjectRef{Id: projectID}))
			if err != nil {
				return c.resumable(sent, err)
			}
			defer stream.Close()

			for stream.Receive() {
				if err := emit(stream.Msg().GetId()); err != nil {
					// The caller's own failure — a broken HTTP connection, most
					// likely. It is never a routing problem, so it must not be
					// retried against another peer.
					return fmt.Errorf("build: listing %q: %w", projectID, err)
				}
				sent++
			}
			return c.resumable(sent, stream.Err())
		})
	})
}

// resumable keeps err's connect code while nothing was handed onwards, and strips
// it once something was. %v, not %w: a wrapped Unavailable, or a lost answer, would
// still be retried.
func (c *Builds) resumable(sent int, err error) error {
	if err == nil || sent == 0 {
		return err
	}
	return fmt.Errorf("build: job listing broke off after %d ids: %v", sent, err)
}

// Cancel stops a job and writes its terminal record.
func (c *Builds) Cancel(ctx context.Context, jobID string) error {
	return c.pool.Do(ctx, func(client *rpc.Client) error {
		jobs := plmv1connect.NewJobServiceClient(client.HTTP(), client.URL(), codec.Option())
		_, err := jobs.Cancel(ctx, connect.NewRequest(&plmv1.JobRef{Id: jobID}))
		return err
	})
}

// Retry re-queues a finished job. It answers nothing but success or failure —
// the caller already sent the id, so there is nothing else this call can tell
// it (plm.proto's Retry returns Empty for the same reason).
func (c *Builds) Retry(ctx context.Context, jobID string) error {
	return c.pool.Do(ctx, func(client *rpc.Client) error {
		jobs := plmv1connect.NewJobServiceClient(client.HTTP(), client.URL(), codec.Option())
		_, err := jobs.Retry(ctx, connect.NewRequest(&plmv1.JobRef{Id: jobID}))
		return err
	})
}

// Follow streams one run's output from `from` to its end and returns the offset
// reached. The request carries the run and offset, so walking to the next peer, or
// asking again after an answer was lost, resumes rather than repeats; only the
// writer answers, others say Unavailable. A
// walk ending Unavailable is a log still to come; an ended run stops at the leader
// with FailedPrecondition. A failing emit is the caller's and stops the walk.
func (c *Builds) Follow(ctx context.Context, jobID string, attempt int32, from int64, emit func(*plmv1.Job_Event) error) (int64, error) {
	return c.read(ctx, jobID, attempt, from, false, emit)
}

// Snapshot is Follow up to what the log holds when it is asked rather than to
// the end of the build, which goes on. It walks to the writer and resumes the
// way Follow does.
func (c *Builds) Snapshot(ctx context.Context, jobID string, attempt int32, from int64, emit func(*plmv1.Job_Event) error) (int64, error) {
	return c.read(ctx, jobID, attempt, from, true, emit)
}

func (c *Builds) read(ctx context.Context, jobID string, attempt int32, from int64, snapshot bool, emit func(*plmv1.Job_Event) error) (int64, error) {
	if emit == nil {
		return from, connect.NewError(connect.CodeInternal, errors.New("build: follow needs somewhere to put the output"))
	}

	offset := from
	var err error
	// A READ WHOSE ANSWER WAS LOST IS ASKED AGAIN from where it reached, which resumes
	// it. Retry.Do rather than Retry.Repeat, which bounds every call after the first,
	// and a follow lasts as long as its build. Do's own answer is the last lost one,
	// which err already holds.
	c.retry.Do(ctx, func() error {
		err = c.pool.Do(ctx, func(client *rpc.Client) error {
			jobs := plmv1connect.NewJobServiceClient(client.HTTP(), client.URL(), codec.Option())
			stream, err := jobs.Follow(ctx, connect.NewRequest(&plmv1.FollowRequest{
				JobId:    jobID,
				Attempt:  attempt,
				Offset:   offset,
				Snapshot: snapshot,
			}))
			if err != nil {
				return err
			}
			defer stream.Close()

			for stream.Receive() {
				ev := stream.Msg()
				if err := emit(ev); err != nil {
					return fmt.Errorf("build: following %q: %w", jobID, err)
				}
				offset = ev.GetOffset()
			}
			return stream.Err()
		})
		if rpc.Lost(err) {
			return err
		}
		return nil
	})
	return offset, err
}
