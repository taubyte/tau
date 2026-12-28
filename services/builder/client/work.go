// Package client is the builder's contract: its name and protocol, the work plm
// hands a run, the events a run's log is made of, and the client plm hands a run
// with. A builder is the private service that builds: plm takes webhooks and the
// job API off the internet and holds the queue and the job records, but no clone
// credentials, no runtime and no way to change what a cloud runs; a builder clones,
// compiles and runs a repository's code, and publishes what it made to manifests. It
// is reached over p2p alone, by plm handing it a run.
package client

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1/builderv1connect"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

// Protocol is "/tau/builder/v1", what a builder serves.
var Protocol = rpc.Protocol(builderv1connect.BuilderServiceName)

// Descriptor is the private service that runs builds, serving builder.proto behind
// Protocol over p2p and facing nothing else.
var Descriptor = service.Descriptor{Name: service.Builder, Protocol: Protocol}

// ErrBusy is a builder asked to run while it runs something.
var ErrBusy = errors.New("builder: already running a job")

// ErrNotCancellable is a cancel a run refused: one in a critical zone (Output's
// Critical), or one that has already ended. Its job settles as the run ends.
var ErrNotCancellable = errors.New("builder: the run cannot be cancelled")

// ErrTurnedAway is a run its builder refused because a cancel for it arrived
// first: the run was cancelled before it began.
var ErrTurnedAway = errors.New("builder: the run was turned away")

// CriticalWithin is the longest a critical zone lasts. A run ends at the latest this
// long after its Within, since a zone it entered in time is still allowed to finish.
const CriticalWithin = 15 * time.Second

// Work is everything a run is given, derived by plm's jobs rather than carried
// in from the push.
type Work struct {
	// JobID is the record this run belongs to. What the run produces is
	// recorded on it, at this attempt.
	JobID string
	// RepositoryKey is the canonical clone identity (pkg/git/repokey).
	RepositoryKey string
	// Ref is the pushed git ref. It already passed ingress's branch-eligibility
	// policy; jobs does not re-filter it.
	Ref string
	// CommitSHA is the pushed head — the "after" of the diff.
	CommitSHA string
	// Before is the last commit build finished for this (repository, ref), from
	// its own history, never the webhook. Empty means no prior commit: a full build.
	Before string
	// ProjectID is the project the repository belongs to, resolved at enqueue time
	// and stored on the record.
	ProjectID string
	// Attempt is which delivery this is, counting from one.
	Attempt uint32
	// Environment is the one deployment this run builds. Empty is a plan: the
	// run reads which environments the commit feeds, and each becomes a job of
	// its own.
	Environment string
	// Prelude is what the plan said, which opens a build's log.
	Prelude string
	// Within is how long the run may take from when it is handed: its claim's
	// deadline less the claim's margin. Zero is unbounded.
	Within time.Duration
	// Configures is whether RepositoryKey is the project's configuration, its main
	// repository: a push of it is a deploy, and of any other a code build.
	Configures bool
}

// Output is where a run puts what it produces, and is the log's writer. Nothing
// here reaches a store: the log goes to a file the node owns
// (services/builder/livelog) and then the asset store, and the job record hears
// about it once, when the job settles. The log is readable and durable once
// Write returns.
type Output interface {
	io.Writer

	// Asset hands over one built artifact of the run's environment as bytes, read
	// to EOF, held to the limits the revision it was built for declares. The key
	// composed from deployment and resource is build's grammar, so a worker arrives
	// at the same one.
	Asset(ctx context.Context, resourceID string, limits registry.Limits, content io.Reader) error

	// Tree hands over one built image as Asset does, as the archive it saves as,
	// which the registry keeps as the tree of its files: an image sharing a layer
	// with another holds it once.
	Tree(ctx context.Context, resourceID string, limits registry.Limits, archive io.Reader) error

	// Deploy hands over what a configuration push compiled for the run's
	// environment, once. Its project, environment and revision are the run's to
	// set: the builder publishes it once the run has succeeded.
	Deploy(p manifests.Publication) error

	// Critical runs step in a critical zone of the run, which a cancel cannot cut:
	// for a step that must not stop halfway. It is entered only while the run is still
	// wanted, and until step returns a cancel is refused (ErrNotCancellable), doing
	// saying why. step runs on a context no cancel reaches, which the builder ends
	// after a bound of its own, so a zone always ends; step must honour it.
	Critical(ctx context.Context, doing string, step func(context.Context) error) error
}

// Builder executes one job, on a builder (services/builder).
type Executor interface {
	// Plan reads which environments the pushed commit feeds, each of which
	// becomes a job of its own. What it writes opens each of those jobs' logs.
	Plan(ctx context.Context, w Work, out io.Writer) ([]string, error)

	// Run executes one job and must return when ctx ends (Cancel, the claim deadline,
	// Close). A run cut short by shutdown is abandoned, so the claim lapses and
	// another node builds it. Leadership loss does not cancel it; the ack catches a
	// stale run before anything is published. An error from Run is terminal: the
	// queue's retry is for a worker that died, not a build that failed.
	Run(ctx context.Context, w Work, out Output) error
}

// Service is a builder as plm hands it runs (pkg/proto/tau/builder/v1): over its
// protocol, or in the caller where a development cloud runs no builder. It runs one
// at a time, and keeps each run's log until plm seals it.
type Builder interface {
	// Plan reads which environments the pushed commit feeds.
	Plan(ctx context.Context, w Work) (*builderv1.Planned, error)
	// Build builds w's environment, and returns once the run has ended.
	Build(ctx context.Context, w Work) (*builderv1.Built, error)
	// Cancel stops the run, whose Plan or Build then returns as it ended.
	Cancel(ctx context.Context, r *builderv1.Run) error
	// Seal ends the run's log with the status build settled its job with, and keeps
	// a build's log in the storage service.
	Seal(ctx context.Context, s *builderv1.Sealing) (*builderv1.Sealed, error)
	// Follow reads the run's log from req's offset.
	Follow(ctx context.Context, req *plmv1.FollowRequest) (Events, error)
}

// Events is a run's log as it is read: Receive blocks until the next event, and is
// io.EOF once the log has ended.
type Events interface {
	Receive() (*plmv1.Job_Event, error)
	Close() error
}

// WorkOf is a run's work as builder.proto carries it.
func WorkOf(w *builderv1.Work) Work {
	return Work{
		JobID:         w.GetJobId(),
		RepositoryKey: w.GetRepositoryKey(),
		Ref:           w.GetRef(),
		CommitSHA:     w.GetCommitSha(),
		Before:        w.GetBefore(),
		ProjectID:     w.GetProjectId(),
		Attempt:       w.GetAttempt(),
		Environment:   w.GetEnvironment(),
		Prelude:       w.GetPrelude(),
		Within:        time.Duration(w.GetWithin()),
		Configures:    w.GetConfigures(),
	}
}

// Proto is w as builder.proto carries it.
func (w Work) Proto() *builderv1.Work {
	return &builderv1.Work{
		JobId:         w.JobID,
		RepositoryKey: w.RepositoryKey,
		Ref:           w.Ref,
		CommitSha:     w.CommitSHA,
		Before:        w.Before,
		ProjectId:     w.ProjectID,
		Attempt:       w.Attempt,
		Environment:   w.Environment,
		Prelude:       w.Prelude,
		Within:        int64(w.Within),
		Configures:    w.Configures,
	}
}
