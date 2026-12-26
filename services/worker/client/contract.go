// Package client is how other services reach a worker: its protocol, what a caller
// names, the refusals and the statuses they travel as, the seams a worker answers,
// the client of one worker, and Workers, which routes a call to the worker placement
// advises.
package client

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1/workerv1connect"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
)

// Protocol is the libp2p protocol id a worker listens on.
var Protocol = rpc.Protocol(workerv1connect.WorkerServiceName)

// Target is what a caller names. It is pkg/specs' Address under the name a worker's
// callers use for it: a gateway names one too, and two spellings of the same five
// fields is where a caller starts converting between them.
type Target = specs.Address

var (
	ErrNoTarget = errors.New("worker: a target with no project, environment, kind or name names nothing")

	// ErrNoOutcome is a transformer that answered with neither arm. It is its
	// own error because choosing one would be this service deciding whether
	// traffic carries on, which is the transformer's decision and nobody else's.
	ErrNoOutcome  = errors.New("worker: that transformer decided neither to forward nor to answer")
	ErrNoRuntime  = errors.New("worker: nothing runs this kind")
	ErrAmbiguous  = errors.New("worker: the kind runs on more than one tier and the resource does not say which")
	ErrNoArtifact = errors.New("worker: the resource is built by the platform and nothing here resolves what it built")
)

// Answers is what the worker's protocol answers: the engine, or a worker a test stands
// up in its place (services/worker/workertest), behind the one wire both speak.
type Answers interface {
	Invoke(ctx context.Context, t Target, req *invoke.Request) (*invoke.Response, error)
	Transform(ctx context.Context, t Target, req *invoke.Request) (*invoke.Outcome, error)
	Route(ctx context.Context, t Target, req *invoke.Request) (*invoke.Routing, error)
	Direct(ctx context.Context, t Target, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error)
	Authorize(ctx context.Context, t Target, conn *invoke.Connection) (*invoke.Verdict, error)
	Lookup(ctx context.Context, t Target, q invoke.Question) (*invoke.Resolution, error)
	Conn(ctx context.Context, t Target, port string) (net.Conn, error)
}

// Admits is what a worker answering admission adds to its protocol: who may attach to
// one instance of a store, and what a route's guard lets a request do. The worker
// service answers it beside its engine; an engine on its own does not. A gateway asks
// it of a browser attaching to a bus, and of a request a route guards.
type Admits interface {
	// AdmitInstance runs the bus's validator for one instance. The handle is
	// the resolved resource; the settings are the compiled `instances:` block.
	//
	// THE METHOD IS NAMED FOR WHAT IT ADMITS rather than being a bare Admit,
	// for the reason KVs.OpenKV is: one type answers this and the tier's own
	// admission at once, and Go cannot have two methods of one name.
	AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error

	// AdmitRequest asks a route's guard whether one request may pass, and with
	// what ops. `at` names the function the gateway declared.
	//
	// IT ANSWERS WITH A SET rather than a bool because a route to a bus needs
	// "may listen, may not send" to be sayable: an attachment is a standing
	// subscription, and granting it wholesale is not the same decision as
	// letting somebody read.
	AdmitRequest(ctx context.Context, at Target, req *invoke.Request) (*invoke.Admission, error)
}

// ErrNoAdmission is a worker that answers no admission.
var ErrNoAdmission = errors.New("worker: this worker answers no admission")

// Crons is what a worker that lists its region's crons adds to its protocol: every
// cron in the deployments placed there. The worker service answers it.
type Crons interface {
	Crons(ctx context.Context) ([]Schedule, error)
}

// ErrNoCrons is a worker that lists no crons.
var ErrNoCrons = errors.New("worker: this worker lists no crons")

// Files is what a worker serving a package's files adds to its protocol: the answer
// to one request out of the files the package's build made, served as a route says.
// The worker service answers it.
type Files interface {
	Files(ctx context.Context, at Target, serving site.Serving, method, path string) (*invoke.Response, error)
}

// ErrNoFiles is a worker that serves no package's files.
var ErrNoFiles = errors.New("worker: this worker serves no package's files")

// Schedule is one cron, resolved: when it fires and what it fires.
type Schedule struct {
	// Handle is the deployment and the cron's own id (specs.Handle), scoping the record
	// of what has fired.
	Handle string

	// ID is the cron's own resource id, which survives a rename. Carried rather than cut
	// back out of Handle.
	ID string

	// Name and Scope are where the cron itself lives, for a message that says
	// which one.
	Name  string
	Scope []string

	// Path is Name and Scope as the absolute namespace an author would type
	// ("/billing/nightly"), rendered where the scope chain is in hand.
	Path string

	// Spec is the cron expression and Timezone is the IANA zone it is written
	// in. A cron expression alone does not name a moment.
	Spec     string
	Timezone string

	// OnOverlap is what to do when the clock comes round and the last run is
	// still going: "skip", "queue" or "allow".
	OnOverlap string

	// Jitter spreads the start randomly across this window, so a fleet reading
	// one schedule does not fire at the same instant.
	Jitter time.Duration

	// Fires is every target this cron edges to, in the form Invoke takes, each with
	// the handle placement knows it by.
	Fires []Callee

	// Starts is every workflow it begins a run of, as the first step's queue grant: a
	// start is a send, not an invocation. The entry record remains on Settings.
	Starts []invoke.Grant

	// Refused, when set, is why this cloud will not fire it, naming the target.
	Refused string
}
