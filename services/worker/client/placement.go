// Client chooses which node runs a request, the one place that choice is made. It
// routes on the placement service's advice: the workers holding an instance of the
// workload first, then those holding the deployment, then the others, each by room
// (any worker can fetch the project). Where placement cannot be asked, it falls back
// to every worker discovery names. A failure to reach a node moves to the next
// candidate; a node that answered is the answer, since retrying a 500 would run the
// workload twice.

package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement/client"
)

var (
	ErrNoHost    = errors.New("placement: no host to dial from")
	ErrNoneReady = errors.New("placement: no worker is ready to take this")
)

// Callee is a workload as a caller reaches it through placement: the address it
// names, and the handle placement knows the resource by when the caller resolved it
// from its compiled project. A worker holding an instance of it is asked first; with
// no handle, the deployment's holders are.
type Callee struct {
	specs.Address
	Handle string
}

// CalleeOf is at as a caller holding the compiled project p names it: with the handle
// of the resource p holds there, the one a worker reports an instance of. A resource
// p does not hold has none, and the worker asked says it is missing.
func CalleeOf(p *specs.Project, at specs.Address) Callee {
	out := Callee{Address: at}
	if _, id, err := p.Resource(at.Scope, at.Kind, at.Name); err == nil {
		out.Handle = specs.Handle(at.Project, at.Environment, id)
	}
	return out
}

// Client is the workers as n reaches them: a request routed to a worker and run
// there.
type Client struct {
	n      taupeer.Node
	advice *placements.Client

	// nodes is a peer id's *node, read without a lock. A node is one libp2p stream
	// multiplexing every call to that peer, so it is worth keeping and worth not
	// opening twice; mu orders opening one against Close.
	nodes  sync.Map
	mu     sync.Mutex
	closed atomic.Bool

	// self is this node's id, which joins the candidates after the others.
	self libp2ppeer.ID
}

// New is the workers as a client on n reaches them: chosen on the advice of the
// placement n finds, else among the workers n finds, each through a stream to it, the
// one on n included. A call goes to each candidate in turn until one takes it: a
// worker that could not be reached, or had no room, did not run it.
func New(n taupeer.Node) (*Client, error) {
	if n == nil {
		return nil, ErrNoHost
	}
	return &Client{n: n, advice: placements.New(n), self: n.ID()}, nil
}

// found is every worker discovery finds, this node first when it runs one.
func (w *Client) found() []libp2ppeer.ID { return discovery.Find(w.n, Protocol).Known() }

// A CALL MADE WHILE NO WORKER IS FOUND WAITS FOR ONE, by the node's retry, as every
// client on the node waits for a service it cannot reach yet: before discovery has
// found a worker, or while a fault hides them all.
func (w *Client) awaited(ctx context.Context) []libp2ppeer.ID {
	var found []libp2ppeer.ID
	rpc.RetryOf(w.n).Do(ctx, func() error {
		if found = w.found(); len(found) == 0 {
			return ErrNoneReady
		}
		return nil
	})
	return found
}

// ready is candidates, waited for as awaited waits.
func (w *Client) ready(ctx context.Context, at Callee, dst []libp2ppeer.ID) []libp2ppeer.ID {
	start := len(dst)
	rpc.RetryOf(w.n).Do(ctx, func() error {
		if dst = w.candidates(ctx, at, dst[:start]); len(dst) == start {
			return ErrNoneReady
		}
		return nil
	})
	return dst
}

// Crons is every cron in the deployments placed in this region, as the first worker
// that answers lists them, asked again when the last answer was lost. When none
// answers, the error carries why each did not, so a caller sees that a worker it
// could not reach is worth asking again.
func (w *Client) Crons(ctx context.Context) ([]Schedule, error) {
	var out []Schedule
	err := rpc.RetryOf(w.n).Repeat(ctx, rpc.LostReads{}, func(ctx context.Context) error {
		var err error
		out, err = w.crons(ctx)
		return err
	})
	return out, err
}

func (w *Client) crons(ctx context.Context) ([]Schedule, error) {
	found := w.awaited(ctx)
	if len(found) == 0 {
		return nil, ErrNoneReady
	}
	var failed []error
	for _, id := range found {
		c, err := w.nodeFor(id)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		crons, err := c.Crons(ctx)
		if err == nil {
			return crons, nil
		}
		failed = append(failed, err)
	}
	return nil, errors.Join(failed...)
}

// Invoke runs one request on whichever node should take it.
func (w *Client) Invoke(ctx context.Context, at Callee, req *invoke.Request) (*invoke.Response, error) {
	var out *invoke.Response
	err := w.somewhere(ctx, at, func(c *node) error {
		var err error
		out, err = c.Invoke(ctx, at.Address, req)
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
func (w *Client) Transform(ctx context.Context, at Callee, req *invoke.Request) (*invoke.Outcome, error) {
	var out *invoke.Outcome
	err := w.somewhere(ctx, at, func(c *node) error {
		var err error
		out, err = c.Transform(ctx, at.Address, req)
		return err
	})
	return out, err
}

// Route asks a router, on whichever node should take it, where one request
// should go.
func (w *Client) Route(ctx context.Context, at Callee, req *invoke.Request) (*invoke.Routing, error) {
	var out *invoke.Routing
	err := w.somewhere(ctx, at, func(c *node) error {
		var err error
		out, err = c.Route(ctx, at.Address, req)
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
func (w *Client) Direct(ctx context.Context, at Callee, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	var out *invoke.Direction
	err := w.somewhere(ctx, at, func(c *node) error {
		var err error
		out, err = c.Direct(ctx, at.Address, conn, peeked)
		return err
	})
	return out, err
}

// Authorize asks a proxy authorizer, on whichever node should take it, whether one
// connection may be carried: the same placement as the workload's, for the reason
// Direct gives.
func (w *Client) Authorize(ctx context.Context, at Callee, conn *invoke.Connection) (*invoke.Verdict, error) {
	var out *invoke.Verdict
	err := w.somewhere(ctx, at, func(c *node) error {
		var err error
		out, err = c.Authorize(ctx, at.Address, conn)
		return err
	})
	return out, err
}

// AdmitInstance asks the validator of the store at handle, on whichever node should
// take its deployment, whether a caller may attach to one of its instances.
func (w *Client) AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error {
	project, environment, _ := specs.SplitHandle(handle)
	at := Callee{Address: specs.Address{Project: project, Environment: environment}}
	return w.somewhere(ctx, at, func(c *node) error {
		return c.AdmitInstance(ctx, handle, settings, instance)
	})
}

// Files answers one request out of a package's built files, on whichever node should
// take the package: a gateway forwards a route serving files as it forwards any
// other. Serving files runs no workload, so one whose answer was lost is asked again.
func (w *Client) Files(ctx context.Context, at Callee, serving site.Serving, method, path string) (*invoke.Response, error) {
	var out *invoke.Response
	err := rpc.RetryOf(w.n).Repeat(ctx, rpc.LostReads{}, func(ctx context.Context) error {
		return w.somewhere(ctx, at, func(c *node) error {
			var err error
			out, err = c.Files(ctx, at.Address, serving, method, path)
			return err
		})
	})
	return out, err
}

// AdmitRequest asks the guard at at, on whichever node should take it, what req may
// do.
func (w *Client) AdmitRequest(ctx context.Context, at Callee, req *invoke.Request) (*invoke.Admission, error) {
	var out *invoke.Admission
	err := w.somewhere(ctx, at, func(c *node) error {
		var err error
		out, err = c.AdmitRequest(ctx, at.Address, req)
		return err
	})
	return out, err
}

// Lookup asks a zone's dns resolver, on whichever node should take it, about one
// name.
func (w *Client) Lookup(ctx context.Context, at Callee, q invoke.Question) (*invoke.Resolution, error) {
	var out *invoke.Resolution
	err := w.somewhere(ctx, at, func(c *node) error {
		var err error
		out, err = c.Lookup(ctx, at.Address, q)
		return err
	})
	return out, err
}

// Conn opens a connection to one of a workload's ports, on whichever node
// should take it.
//
// IT DOES NOT GO THROUGH A NODE, and that is the one place this package parts from
// its own shape. The raw protocol is not connect, so there is no node to hang a
// method on — what it needs is the PEER, which nodeFor exists to hide. Building an
// http.Client to reach something that is not HTTP would make the two look alike and
// help nobody.
func (w *Client) Conn(ctx context.Context, at Callee, port string) (net.Conn, error) {
	var held [16]libp2ppeer.ID
	candidates := w.ready(ctx, at, held[:0])
	if len(candidates) == 0 {
		return nil, ErrNoneReady
	}

	var failed []error
	for _, peer := range candidates {
		conn, err := dialWorkload(ctx, w.n, peer, at.Address, port)
		if err == nil {
			return conn, nil
		}

		// A NODE THE OPEN REACHED IS THE ANSWER: it may have opened the connection,
		// and a target that resolves nowhere resolves nowhere on every node. Only a
		// node the Open never reached, or one whose `Opened` says it could not
		// reach the workload, is worth another try.
		if !errors.Is(err, errNotReached) && !errors.Is(err, ErrUnreachableNode) {
			return nil, err
		}
		failed = append(failed, err)
	}
	return nil, fmt.Errorf("placement: no worker took a connection for %s/%s: %w", at.Kind, at.Name, errors.Join(failed...))
}

// somewhere runs call against the warmest node that will take this address,
// trying the next one only when a node could not be REACHED or had no room, until
// every candidate has been asked. When none took it, the error carries why each did
// not: none ran it, and one that could not be reached is worth asking again.
func (w *Client) somewhere(ctx context.Context, at Callee, call func(*node) error) error {
	var held [16]libp2ppeer.ID
	candidates := w.ready(ctx, at, held[:0])
	if len(candidates) == 0 {
		return ErrNoneReady
	}

	var failed []error
	for _, peer := range candidates {
		c, err := w.nodeFor(peer)
		if err != nil {
			failed = append(failed, err)
			continue
		}

		if err := call(c); err == nil {
			return nil
		} else {
			// A NODE THAT ANSWERED IS THE ANSWER. Only a failure to reach it is
			// worth another node — anything else is the workload's own outcome,
			// and running it again would run it twice.
			if !unreachable(err) {
				return err
			}
			failed = append(failed, err)
		}
	}
	return fmt.Errorf("placement: no worker took %s/%s: %w", at.Kind, at.Name, errors.Join(failed...))
}

// candidates appends to dst the peers that could take this, as placement advises
// them: those holding an instance of the workload first, since a hot one starts
// nothing; then those holding the deployment, since a warm node with less room is
// still the better choice than a cold one with more — the fetch it saves is a
// whole compiled project over the wire. Where placement cannot be asked, every
// worker discovery names, and this node's own.
func (w *Client) candidates(ctx context.Context, at Callee, dst []libp2ppeer.ID) []libp2ppeer.ID {
	start := len(dst)
	if at.Handle != "" {
		if instances, err := w.advice.Advise(ctx, service.Worker, at.Handle); err == nil {
			for _, c := range instances {
				if c.Holds {
					dst = append(dst, c.Peer)
				}
			}
		}
	}
	hot := len(dst)

	advice, err := w.advice.Advise(ctx, service.Worker, placements.Deployment(at.Project, at.Environment))
	if err == nil && len(advice) > 0 {
		for _, c := range advice {
			if !slices.Contains(dst[start:hot], c.Peer) {
				dst = append(dst, c.Peer)
			}
		}
		return dst
	}
	// This node's own worker, when it runs one, joins the others after them: a node
	// does not favour itself.
	found := w.found()
	for _, id := range found {
		if id != w.self && !slices.Contains(dst[start:hot], id) {
			dst = append(dst, id)
		}
	}
	if slices.Contains(found, w.self) && !slices.Contains(dst[start:hot], w.self) {
		dst = append(dst, w.self)
	}
	return dst
}

// nodeFor is how this node talks to that one: over one kept node client, which the
// transport carries in memory when it is this node.
func (w *Client) nodeFor(id libp2ppeer.ID) (*node, error) {
	if w.closed.Load() {
		return nil, errClosed
	}
	if held, ok := w.nodes.Load(id); ok {
		return held.(*node), nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed.Load() {
		return nil, errClosed
	}
	if held, ok := w.nodes.Load(id); ok {
		return held.(*node), nil
	}

	c, err := dial(w.n, id)
	if err != nil {
		return nil, err
	}
	w.nodes.Store(id, c)
	return c, nil
}

var errClosed = errors.New("placement: closed")

// Close releases every stream this holds. It is idempotent.
func (w *Client) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed.Swap(true) {
		return nil
	}
	w.nodes.Range(func(id, held any) bool {
		held.(*node).Close()
		w.nodes.Delete(id)
		return true
	})
	return w.advice.Close()
}

// unreachable reports whether a failure was about the node rather than about the
// request: getting to it, or its room.
//
// IT IS A WHITELIST OF SENTINELS AND NOT A STRING MATCH. worker's client maps
// every status it recognises back to a sentinel, so "the deployment is missing
// a piece" and "no route to this peer" are distinguishable — and only the
// second is worth another node.
//
// A CALL THAT REACHED THE NODE AND LOST ITS ANSWER IS NEITHER: a failure connect
// made on this side, of a call whose stream was open, and not one the node sent.
// The request went, so the node may have run it, and running it again would run it
// twice.
func unreachable(err error) bool {
	var lost *connect.Error
	switch {
	case errors.Is(err, invoke.ErrRan):
		// The node ran it, and it failed. Running it again would run it twice.
		return false
	case errors.Is(err, invoke.ErrAtCapacity):
		// The node had no room and ran nothing, so another may take it.
		return true
	case errors.Is(err, ErrNoTarget),
		errors.Is(err, specs.ErrNotFound),
		errors.Is(err, ErrNoRuntime),
		errors.Is(err, ErrAmbiguous),
		errors.Is(err, ErrNoArtifact),
		errors.Is(err, invoke.ErrNoRuntime):
		// The deployment is missing a piece, or holds no such target. Every node is
		// missing it.
		return false
	case errors.Is(err, ErrNoOutcome):
		// The node ran it, and it decided nothing. Running it again would run it twice.
		return false
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// The caller gave up, or the budget is spent. Another node cannot help.
		return false
	case rpc.Unreached(err):
		return true
	case errors.As(err, &lost) && !connect.IsWireError(err):
		return false
	}
	return true
}
