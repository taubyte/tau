// Package placement chooses which node runs a request, the one place that choice is
// made. It routes on the placement service's advice for the deployment: the workers
// holding it first, then the others, each by room (any worker can fetch the
// project). Where placement cannot be asked, it falls back to every worker
// discovery names. A failure to reach a node moves to the next candidate; a node
// that answered is the answer, since retrying a 500 would run the workload twice.
package placement

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement"
	"github.com/taubyte/tau/services/worker/engine"
)

// Advisor is the placement service as this package reads it: which workers can
// serve a deployment, those holding it first. *services/placement.Client satisfies
// it; the interface is here so the choice can be tested against a table.
type Advisor interface {
	Advise(ctx context.Context, service, resource string) ([]placements.Candidate, error)
}

// Discovered is every worker discovery names, which a request falls back to when
// placement cannot be asked.
type Discovered interface {
	Found() ([]libp2ppeer.ID, error)
}

// Invoker is what a chosen node is asked to do. *services/worker.Client
// satisfies it; a local *worker.Service does too, which is what lets a node
// answer its own request without a stream.
type Invoker interface {
	Invoke(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Response, error)
}

// Transformer is an Invoker that can also run a transformer.
//
// A SECOND INTERFACE FOR THE REASON invoke.Transforms IS ONE: this is what a
// worker offers, and something standing in for a worker in a test need not offer
// it to be a worker. A local worker and a remote client both do.
type Transformer interface {
	Transform(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Outcome, error)
}

// Conns is a local worker that can hand out a connection, which is what lets a
// node reach its own workload without a stream to itself.
type Conns interface {
	Conn(ctx context.Context, t engine.Target, port string) (net.Conn, error)
}

// Routes is an Invoker that can also ask a router where a request goes.
type Routes interface {
	Route(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Routing, error)
}

// Directs is an Invoker that can also ask a PROXY router where a connection
// goes, and Shapes one that can run a chunk through a proxy transformer. Two
// more for the reason Routes is one: only some workers serve those worlds.
type Directs interface {
	Direct(ctx context.Context, at specs.Address, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error)
}

type Shapes interface {
	Shape(ctx context.Context, at specs.Address, s *invoke.Stream) (*invoke.Shaping, error)
}

// Admits is an Invoker that also answers admission: who may attach to one instance of
// a store, and what a route's guard lets a request do.
type Admits interface {
	AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error
	AdmitRequest(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Admission, error)
}

// Looks is an Invoker that can also ask a zone's dns resolver about a name.
type Looks interface {
	Lookup(ctx context.Context, at specs.Address, q invoke.Question) (*invoke.Resolution, error)
}

var (
	ErrNoHost    = errors.New("placement: no host to dial from")
	ErrNoAdvisor = errors.New("placement: nothing to ask where a request goes")
	ErrNoWorkers = errors.New("placement: no worker is ready to take this")
)

const (
	// DefaultAttempts is how many nodes are tried before giving up. It is small
	// on purpose: a request that has been refused three times is not going to
	// be taken by the fourth, and the caller is waiting.
	DefaultAttempts = 3
)

type Option func(*options) error

type options struct {
	local    Invoker
	attempts int
}

// WithLocal is this node's own worker, used when the router picks this peer.
//
// IT SAVES A STREAM TO ITSELF, and that is all it is: the choice is made the
// same way either way, so a node does not favour itself. Favouring itself is
// how one node in a fleet ends up serving everything it is asked and nothing it
// is not.
func WithLocal(w Invoker) Option {
	return func(o *options) error {
		if w == nil {
			return errors.New("placement: a nil local worker")
		}
		o.local = w
		return nil
	}
}

// WithAttempts is how many nodes are tried before giving up.
func WithAttempts(n int) Option {
	return func(o *options) error {
		if n < 1 {
			return fmt.Errorf("placement: %d attempts is not a try", n)
		}
		o.attempts = n
		return nil
	}
}

// Workers routes a request to a worker and runs it there.
type Workers struct {
	host       host.Host
	advisor    Advisor
	discovered Discovered
	opts       options

	// owned is what this made itself and closes with it.
	owned io.Closer

	// clients is a peer id's *worker.Client, read without a lock. A client is one
	// libp2p stream multiplexing every call to that peer, so it is worth keeping and
	// worth not opening twice; mu orders opening one against Close.
	clients sync.Map
	mu      sync.Mutex
	closed  atomic.Bool

	// self is this node's id, so a request for this node is recognised without
	// decoding a peer id.
	self string
}

// On is the workers as a service on h reaches them, chosen on placement's advice,
// each through a stream to it, the one on h's node included.
func On(h service.Host, opts ...Option) (*Workers, error) {
	advisor := placements.NewClient(h)
	w, err := New(h.Peer().Host(), advisor, discovered{h}, opts...)
	if err != nil {
		advisor.Close()
		return nil, err
	}
	w.owned = advisor
	return w, nil
}

// discovered is the workers discovery names to h.
type discovered struct{ h service.Host }

func (d discovered) Found() ([]libp2ppeer.ID, error) { return service.Found(d.h, engine.Protocol) }

// New builds a router over a host, placement's advice, and the workers it falls
// back to.
func New(h host.Host, advisor Advisor, workers Discovered, opts ...Option) (*Workers, error) {
	if h == nil {
		return nil, ErrNoHost
	}
	if advisor == nil || workers == nil {
		return nil, ErrNoAdvisor
	}

	o := options{attempts: DefaultAttempts}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, err
		}
	}

	return &Workers{host: h, advisor: advisor, discovered: workers, opts: o, self: h.ID().String()}, nil
}

// Invoke runs one request on whichever node should take it.
func (w *Workers) Invoke(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Response, error) {
	var out *invoke.Response
	err := w.somewhere(ctx, at, func(inv Invoker) error {
		var err error
		out, err = inv.Invoke(ctx, at, req)
		return err
	})
	return out, err
}

// Transform runs one request through a transformer on whichever node should
// take it.
//
// IT IS THE SAME PLACEMENT, and that is the point rather than an economy: a
// transformer is a workload of the same deployment, so the node that is warm for
// the project is warm for its transformers too. A gateway that ran them itself
// would need a component tier on every edge node and would lose the warmth.
func (w *Workers) Transform(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Outcome, error) {
	var out *invoke.Outcome
	err := w.somewhere(ctx, at, func(inv Invoker) error {
		t, ok := inv.(Transformer)
		if !ok {
			return fmt.Errorf("%w: that worker runs no transformer", ErrNoWorkers)
		}
		var err error
		out, err = t.Transform(ctx, at, req)
		return err
	})
	return out, err
}

// Route asks a router, on whichever node should take it, where one request
// should go.
func (w *Workers) Route(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Routing, error) {
	var out *invoke.Routing
	err := w.somewhere(ctx, at, func(inv Invoker) error {
		r, ok := inv.(Routes)
		if !ok {
			return fmt.Errorf("%w: that worker runs no router", ErrNoWorkers)
		}
		var err error
		out, err = r.Route(ctx, at, req)
		return err
	})
	return out, err
}

// Direct asks a proxy router, on whichever node should take it, where one
// connection goes.
//
// IT IS THE SAME PLACEMENT AS THE WORKLOAD'S, which is the point rather than an
// economy: a router is a workload of the same deployment, so the node warm for
// the project is warm for its router too.
func (w *Workers) Direct(ctx context.Context, at specs.Address, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	var out *invoke.Direction
	err := w.somewhere(ctx, at, func(inv Invoker) error {
		d, ok := inv.(Directs)
		if !ok {
			return fmt.Errorf("%w: that worker runs no proxy router", ErrNoWorkers)
		}
		var err error
		out, err = d.Direct(ctx, at, conn, peeked)
		return err
	})
	return out, err
}

// Shape runs one chunk of a connection through a proxy transformer, on
// whichever node should take it.
//
// EVERY CHUNK IS PLACED AGAIN, and that is worth saying out loud: the
// transformer carries no state of its own — it comes in and goes out with the
// call — so two chunks of one connection may legitimately be shaped by two
// nodes. That is what makes a transformer on a proxy survive a node going away
// mid-conversation, and it is the whole reason the state is not kept in the
// instance.
func (w *Workers) Shape(ctx context.Context, at specs.Address, s *invoke.Stream) (*invoke.Shaping, error) {
	var out *invoke.Shaping
	err := w.somewhere(ctx, at, func(inv Invoker) error {
		sh, ok := inv.(Shapes)
		if !ok {
			return fmt.Errorf("%w: that worker runs no proxy transformer", ErrNoWorkers)
		}
		var err error
		out, err = sh.Shape(ctx, at, s)
		return err
	})
	return out, err
}

// AdmitInstance asks the validator of the store at handle, on whichever node should
// take its deployment, whether a caller may attach to one of its instances.
func (w *Workers) AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error {
	project, environment, _ := specs.SplitHandle(handle)
	at := specs.Address{Project: project, Environment: environment}
	return w.somewhere(ctx, at, func(inv Invoker) error {
		a, ok := inv.(Admits)
		if !ok {
			return fmt.Errorf("%w: that worker answers no admission", ErrNoWorkers)
		}
		return a.AdmitInstance(ctx, handle, settings, instance)
	})
}

// AdmitRequest asks the guard at at, on whichever node should take it, what req may
// do.
func (w *Workers) AdmitRequest(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Admission, error) {
	var out *invoke.Admission
	err := w.somewhere(ctx, at, func(inv Invoker) error {
		a, ok := inv.(Admits)
		if !ok {
			return fmt.Errorf("%w: that worker answers no admission", ErrNoWorkers)
		}
		var err error
		out, err = a.AdmitRequest(ctx, at, req)
		return err
	})
	return out, err
}

// Lookup asks a zone's dns resolver, on whichever node should take it, about one
// name.
func (w *Workers) Lookup(ctx context.Context, at specs.Address, q invoke.Question) (*invoke.Resolution, error) {
	var out *invoke.Resolution
	err := w.somewhere(ctx, at, func(inv Invoker) error {
		l, ok := inv.(Looks)
		if !ok {
			return fmt.Errorf("%w: that worker runs no dns resolver", ErrNoWorkers)
		}
		var err error
		out, err = l.Lookup(ctx, at, q)
		return err
	})
	return out, err
}

// Conn opens a connection to one of a workload's ports, on whichever node
// should take it.
//
// IT DOES NOT GO THROUGH Invoker, and that is the one place this package parts
// from its own shape. The raw protocol is not connect, so there is no client to
// hang a method on — what it needs is the PEER, which invokerFor exists to hide.
// Building an http.Client to reach something that is not HTTP would make the two
// look alike and help nobody.
//
// THE LOCAL SHORTCUT IS THE SAME ONE: if this node is the answer and a local
// worker was injected, the connection is made here rather than over a stream to
// ourselves.
func (w *Workers) Conn(ctx context.Context, at specs.Address, port string) (net.Conn, error) {
	var held [16]string
	candidates := w.candidates(ctx, at, held[:0])
	if len(candidates) == 0 {
		return nil, ErrNoWorkers
	}

	var last error
	for i, peer := range candidates {
		if i >= w.opts.attempts {
			break
		}

		conn, err := w.connectTo(ctx, peer, at, port)
		if err == nil {
			return conn, nil
		}

		// A NODE THAT ANSWERED IS THE ANSWER, and `Opened` is what makes that
		// knowable: a target that resolves nowhere resolves nowhere on every
		// node, so only a node that could not REACH it is worth another try.
		if !unreachable(err) && !errors.Is(err, engine.ErrUnreachableNode) {
			return nil, err
		}
		last = err
	}

	if last == nil {
		last = ErrNoWorkers
	}
	return nil, fmt.Errorf("placement: no worker took a connection for %s/%s: %w", at.Kind, at.Name, last)
}

func (w *Workers) connectTo(ctx context.Context, id string, at specs.Address, port string) (net.Conn, error) {
	peerID, err := libp2ppeer.Decode(id)
	if err != nil {
		return nil, fmt.Errorf("placement: %q is not a peer: %w", id, err)
	}
	if w.opts.local != nil && peerID == w.host.ID() {
		if c, ok := w.opts.local.(Conns); ok {
			return c.Conn(ctx, engine.Target(at), port)
		}
	}
	return engine.DialWorkload(ctx, w.host, peerID, at, port)
}

// somewhere runs call against the warmest node that will take this address,
// trying the next one only when a node could not be REACHED.
func (w *Workers) somewhere(ctx context.Context, at specs.Address, call func(Invoker) error) error {
	var held [16]string
	candidates := w.candidates(ctx, at, held[:0])
	if len(candidates) == 0 {
		return ErrNoWorkers
	}

	var last error
	for i, peer := range candidates {
		if i >= w.opts.attempts {
			break
		}

		invoker, err := w.invokerFor(peer)
		if err != nil {
			last = err
			continue
		}

		if err := call(invoker); err == nil {
			return nil
		} else {
			// A NODE THAT ANSWERED IS THE ANSWER. Only a failure to reach it is
			// worth another node — anything else is the workload's own outcome,
			// and running it again would run it twice.
			if !unreachable(err) {
				return err
			}
			last = err
		}
	}

	if last == nil {
		last = ErrNoWorkers
	}
	return fmt.Errorf("placement: no worker took %s/%s: %w", at.Kind, at.Name, last)
}

// candidates appends to dst the peers that could take this, as placement advises
// them: those holding the deployment first, since a warm node with less room is
// still the better choice than a cold one with more — the fetch it saves is a
// whole compiled project over the wire. Where placement cannot be asked, every
// worker discovery names, and this node's own.
func (w *Workers) candidates(ctx context.Context, at specs.Address, dst []string) []string {
	advice, err := w.advisor.Advise(ctx, engine.Descriptor.Name, placements.Deployment(at.Project, at.Environment))
	if err == nil && len(advice) > 0 {
		for _, c := range advice {
			dst = append(dst, c.Peer.String())
		}
		return dst
	}
	// This node's own worker, when it runs one, joins the others after them: a node
	// does not favour itself.
	found, _ := w.discovered.Found()
	for _, id := range found {
		if id.String() != w.self {
			dst = append(dst, id.String())
		}
	}
	if w.opts.local != nil || slices.Contains(found, w.host.ID()) {
		dst = append(dst, w.self)
	}
	return dst
}

// invokerFor is how this node talks to that one: directly when it is this node,
// and over one kept stream otherwise.
func (w *Workers) invokerFor(id string) (Invoker, error) {
	if w.opts.local != nil && id == w.self {
		return w.opts.local, nil
	}
	if w.closed.Load() {
		return nil, errClosed
	}
	if held, ok := w.clients.Load(id); ok {
		return held.(*engine.Client), nil
	}

	peerID, err := libp2ppeer.Decode(id)
	if err != nil {
		return nil, fmt.Errorf("placement: %q is not a peer: %w", id, err)
	}
	if w.opts.local != nil && peerID == w.host.ID() {
		return w.opts.local, nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed.Load() {
		return nil, errClosed
	}
	if held, ok := w.clients.Load(id); ok {
		return held.(*engine.Client), nil
	}

	c, err := engine.NewClient(w.host, peerID)
	if err != nil {
		return nil, err
	}
	w.clients.Store(id, c)
	return c, nil
}

var errClosed = errors.New("placement: closed")

// Close releases every stream this holds. It is idempotent.
func (w *Workers) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed.Swap(true) {
		return nil
	}
	w.clients.Range(func(id, held any) bool {
		held.(*engine.Client).Close()
		w.clients.Delete(id)
		return true
	})
	if w.owned != nil {
		return w.owned.Close()
	}
	return nil
}

// unreachable reports whether a failure was about getting to the node rather
// than about the request.
//
// IT IS A WHITELIST OF SENTINELS AND NOT A STRING MATCH. worker's client maps
// every status it recognises back to a sentinel, so "the deployment is missing
// a piece" and "no route to this peer" are distinguishable — and only the
// second is worth another node.
func unreachable(err error) bool {
	switch {
	case errors.Is(err, engine.ErrNoTarget),
		errors.Is(err, engine.ErrNoRuntime),
		errors.Is(err, engine.ErrAmbiguous),
		errors.Is(err, engine.ErrNoArtifact),
		errors.Is(err, engine.ErrNoSecrets),
		errors.Is(err, invoke.ErrNoRuntime):
		// The deployment is missing a piece. Every node is missing it.
		return false
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// The caller gave up, or the budget is spent. Another node cannot help.
		return false
	}
	return true
}
