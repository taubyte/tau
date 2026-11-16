// Package plmtest is plm's queue on the network for the tests of services that hand it
// a push: it takes the pushes a test lets through and refuses the rest as plm does,
// found by discovery as plm is.
package plmtest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
	"github.com/taubyte/tau/services/plm/descriptor"
)

// Push is one push the queue was handed.
type Push struct {
	Repository, Ref, Commit string
}

// Queue takes every push, as plm's QueueService does for a ref it builds, unless a
// test narrowed the refs it builds or made it fail.
type Queue struct {
	plmv1connect.UnimplementedQueueServiceHandler

	mu       sync.Mutex
	pushes   []Push
	refs     []string
	err      error
	deadline time.Time
}

// Serve runs a queue on in until the test ends.
func Serve(t testing.TB, in *servicetest.Instance) *Queue {
	t.Helper()
	q := &Queue{}
	mux := http.NewServeMux()
	mux.Handle(plmv1connect.NewQueueServiceHandler(q, codec.Option()))
	srv, err := rpc.Listen(t.Context(), in.Host(), descriptor.Protocol, mux)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return q
}

// Builds is the refs plm builds from now on; a push of any other is refused as plm
// refuses it. None is every ref.
func (q *Queue) Builds(refs ...string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.refs = refs
}

// Fail answers every push with err from now on, as plm out of reach or refusing; a
// connect error crosses with its code. Nil takes pushes again.
func (q *Queue) Fail(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.err = err
}

// Pushes is every push the queue was handed, taken or not, in order.
func (q *Queue) Pushes() []Push {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.pushes)
}

// Deadline is the deadline the last push was handed with, zero for none.
func (q *Queue) Deadline() time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.deadline
}

// ErrNotBuilt is a ref plm builds no job for.
var ErrNotBuilt = errors.New("is not a ref this cloud builds")

func (q *Queue) Enqueue(ctx context.Context, req *connect.Request[plmv1.PushEvent]) (*connect.Response[plmv1.JobRef], error) {
	p := Push{Repository: req.Msg.GetRepositoryKey(), Ref: req.Msg.GetRef(), Commit: req.Msg.GetCommitSha()}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pushes = append(q.pushes, p)
	q.deadline, _ = ctx.Deadline()
	switch {
	case q.err != nil:
		var ce *connect.Error
		if errors.As(q.err, &ce) {
			return nil, ce
		}
		return nil, connect.NewError(connect.CodeInternal, q.err)
	case len(q.refs) > 0 && !slices.Contains(q.refs, p.Ref):
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s %w", p.Ref, ErrNotBuilt))
	}
	return connect.NewResponse(&plmv1.JobRef{Id: JobOf(p)}), nil
}

// JobOf is the job the queue answers p with: one per push, as plm's is.
func JobOf(p Push) string {
	sum := sha256.Sum256([]byte(p.Repository + "\x00" + p.Ref + "\x00" + p.Commit))
	return hex.EncodeToString(sum[:])
}
