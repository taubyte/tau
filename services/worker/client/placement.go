// Client runs a request on the workers its caller names, in the order it names them.
// The caller asks placement which workers those are (services/placement/client's
// Workers) and hands them over; this client asks nobody else and finds no worker of
// its own. A failure to reach a node, or a node with no room, moves to the next one; a
// node that answered is the answer, since retrying a 500 would run the workload twice.

package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
)

var (
	ErrNoHost = errors.New("worker: no host to dial from")
	// ErrNoneNamed is a call handed no worker to run it on.
	ErrNoneNamed = errors.New("worker: no worker was named to take this")
	// ErrNoneFound is a listing made while discovery finds no worker to ask.
	ErrNoneFound = errors.New("worker: no worker is found to ask")
)

// Callee is a workload as a caller asks placement about it: the address it names,
// and the handle placement knows the resource by when the caller resolved it from its
// compiled project. With a handle, the workers holding an instance of it come first.
type Callee struct {
	specs.Address
	Handle string
}

// Placed is a workload and the workers placement named for it, in the order they
// are asked.
type Placed struct {
	specs.Address
	Workers []libp2ppeer.ID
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

// Client is the workers as n reaches them: a request run on a worker its caller
// named.
type Client struct {
	n taupeer.Node

	// nodes is a peer id's *node, read without a lock. A node is one libp2p stream
	// multiplexing every call to that peer, so it is worth keeping and worth not
	// opening twice; mu orders opening one against Close.
	nodes  sync.Map
	mu     sync.Mutex
	closed atomic.Bool
}

// New is the workers as a client on n reaches them, each through a stream to it, the
// one on n included. A call goes to each worker its caller named in turn until one
// takes it: a worker that could not be reached, or had no room, did not run it.
func New(n taupeer.Node) (*Client, error) {
	if n == nil {
		return nil, ErrNoHost
	}
	return &Client{n: n}, nil
}

// A LISTING MADE WHILE NO WORKER IS FOUND WAITS FOR ONE, by the node's retry, as every
// client on the node waits for a service it cannot reach yet: before discovery has
// found a worker, or while a fault hides them all. It lists; it routes no request.
func (w *Client) awaited(ctx context.Context) []libp2ppeer.ID {
	var found []libp2ppeer.ID
	rpc.RetryOf(w.n).Do(ctx, func() error {
		if found = discovery.Find(w.n, Protocol).Known(); len(found) == 0 {
			return ErrNoneFound
		}
		return nil
	})
	return found
}

// Crons is every cron in the deployments placed in this region, as the first worker
// discovery finds that answers lists them, asked again when the last answer was lost:
// every worker lists the same crons, so which one answers is not a placement. When
// none answers, the error carries why each did not, so a caller sees that a worker it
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
		return nil, ErrNoneFound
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

// Invoke runs one request on the workers named for it.
func (w *Client) Invoke(ctx context.Context, to Placed, req *invoke.Request) (*invoke.Response, error) {
	var out *invoke.Response
	err := w.somewhere(ctx, to, func(c *node) error {
		var err error
		out, err = c.Invoke(ctx, to.Address, req)
		return err
	})
	return out, err
}

// Transform runs one request through a transformer on the workers named for it.
//
// IT IS THE SAME PLACEMENT, and that is the point rather than an economy: a
// transformer is a workload of the same deployment, so the node that is warm for
// the project is warm for its transformers too. A gateway that ran them itself
// would need a component tier on every edge node and would lose the warmth.
func (w *Client) Transform(ctx context.Context, to Placed, req *invoke.Request) (*invoke.Outcome, error) {
	var out *invoke.Outcome
	err := w.somewhere(ctx, to, func(c *node) error {
		var err error
		out, err = c.Transform(ctx, to.Address, req)
		return err
	})
	return out, err
}

// Route asks a router, on the workers named for it, where one request
// should go.
func (w *Client) Route(ctx context.Context, to Placed, req *invoke.Request) (*invoke.Routing, error) {
	var out *invoke.Routing
	err := w.somewhere(ctx, to, func(c *node) error {
		var err error
		out, err = c.Route(ctx, to.Address, req)
		return err
	})
	return out, err
}

// Direct asks a proxy router, on the workers named for it, where one
// connection goes.
//
// IT IS THE SAME PLACEMENT AS THE WORKLOAD'S, which is the point rather than an
// economy: a router is a workload of the same deployment, so the node warm for
// the project is warm for its router too.
func (w *Client) Direct(ctx context.Context, to Placed, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	var out *invoke.Direction
	err := w.somewhere(ctx, to, func(c *node) error {
		var err error
		out, err = c.Direct(ctx, to.Address, conn, peeked)
		return err
	})
	return out, err
}

// Authorize asks a proxy authorizer, on the workers named for it, whether one
// connection may be carried: the same placement as the workload's, for the reason
// Direct gives.
func (w *Client) Authorize(ctx context.Context, to Placed, conn *invoke.Connection) (*invoke.Verdict, error) {
	var out *invoke.Verdict
	err := w.somewhere(ctx, to, func(c *node) error {
		var err error
		out, err = c.Authorize(ctx, to.Address, conn)
		return err
	})
	return out, err
}

// AdmitInstance asks the validator of the store at handle, on the workers named for
// its deployment, whether a caller may attach to one of its instances.
func (w *Client) AdmitInstance(ctx context.Context, to Placed, handle string, settings map[string]string, instance string) error {
	return w.somewhere(ctx, to, func(c *node) error {
		return c.AdmitInstance(ctx, handle, settings, instance)
	})
}

// Files answers one request out of a package's built files, on the workers named for
// the package: a gateway forwards a route serving files as it forwards any
// other. Serving files runs no workload, so one whose answer was lost is asked again.
func (w *Client) Files(ctx context.Context, to Placed, serving site.Serving, method, path string) (*invoke.Response, error) {
	var out *invoke.Response
	err := rpc.RetryOf(w.n).Repeat(ctx, rpc.LostReads{}, func(ctx context.Context) error {
		return w.somewhere(ctx, to, func(c *node) error {
			var err error
			out, err = c.Files(ctx, to.Address, serving, method, path)
			return err
		})
	})
	return out, err
}

// AdmitRequest asks the guard at at, on the workers named for it, what req may
// do.
func (w *Client) AdmitRequest(ctx context.Context, to Placed, req *invoke.Request) (*invoke.Admission, error) {
	var out *invoke.Admission
	err := w.somewhere(ctx, to, func(c *node) error {
		var err error
		out, err = c.AdmitRequest(ctx, to.Address, req)
		return err
	})
	return out, err
}

// Lookup asks a zone's dns resolver, on the workers named for it, about one
// name.
func (w *Client) Lookup(ctx context.Context, to Placed, q invoke.Question) (*invoke.Resolution, error) {
	var out *invoke.Resolution
	err := w.somewhere(ctx, to, func(c *node) error {
		var err error
		out, err = c.Lookup(ctx, to.Address, q)
		return err
	})
	return out, err
}

// Conn opens a connection to one of a workload's ports, on the workers named for it.
//
// IT DOES NOT GO THROUGH A NODE, and that is the one place this package parts from
// its own shape. The raw protocol is not connect, so there is no node to hang a
// method on — what it needs is the PEER, which nodeFor exists to hide. Building an
// http.Client to reach something that is not HTTP would make the two look alike and
// help nobody.
func (w *Client) Conn(ctx context.Context, to Placed, port string) (net.Conn, error) {
	if len(to.Workers) == 0 {
		return nil, ErrNoneNamed
	}

	var failed []error
	for _, peer := range to.Workers {
		conn, err := dialWorkload(ctx, w.n, peer, to.Address, port)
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
	return nil, fmt.Errorf("worker: no worker took a connection for %s/%s: %w", to.Kind, to.Name, errors.Join(failed...))
}

// somewhere runs call on the first named worker that takes it, trying the next one
// only when a node could not be REACHED or had no room, until every one has been
// asked. When none took it, the error carries why each did not: none ran it, and one
// that could not be reached is worth asking again.
func (w *Client) somewhere(ctx context.Context, to Placed, call func(*node) error) error {
	if len(to.Workers) == 0 {
		return ErrNoneNamed
	}

	var failed []error
	for _, peer := range to.Workers {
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
	return fmt.Errorf("worker: no worker took %s/%s: %w", to.Kind, to.Name, errors.Join(failed...))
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

var errClosed = errors.New("worker: closed")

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
	return nil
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
