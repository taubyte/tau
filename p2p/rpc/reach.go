package rpc

import (
	"context"
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"
)

// reach.go is how a client keeps reaching one service: ask who serves it, dial that
// one, and hold the client while it stays the answer. The answer may be this node,
// which its host reaches in memory (Self), so a service beside the caller is called
// through the same client as one anywhere else.
//
// # What this does not decide
//
// WHO to call is the caller's: its [Picker] names the peer, from p2p discovery. A
// transport package that imported a service to answer it would have the dependency
// backwards.
//
// # This is not leader forwarding, and the two must not be merged
//
// services/*/forward.go answers a different question: "which peer may WRITE
// this", where the answer is a consensus group's leader, it changes on an
// election, and being wrong is a refused write rather than an extra hop. This
// answers "which node runs this service", where the answer comes from
// discovery and being wrong costs a retry. A forward that reached a node because
// it merely RUNS the service would be a write to a follower.

// Picker names the node a service is reached at, from p2p discovery.
type Picker interface {
	Pick(ctx context.Context) (peer.ID, error)
}

// Dialer opens a client of T onto the node at p.
type Dialer[T any] interface {
	Dial(p peer.ID) (T, error)
}

// Reacher is one service, reached through whichever node currently answers for it.
// It is safe for concurrent use.
//
// Its picker and dialer are each asked at CALL time and not at construction:
// services on a node start concurrently, a node can go, and which one answers is a
// routing question rather than a wiring one.
type Reacher[T any] struct {
	pick Picker
	dial Dialer[T]

	// retry is how long a call waits for the service to be reachable.
	retry Retry

	// mu guards the one client this holds, opened on first use and re-opened
	// if the peer it was opened for stops being the answer.
	mu     sync.Mutex
	at     peer.ID
	client T
	held   bool
}

// Reach is a service as pick names its node and dial opens a client onto it;
// whatever dial returns is closed by [Reacher.Close] if it has a Close method.
// pick's error is returned as it came, once retry runs out, so the caller's own
// sentinel survives.
func Reach[T any](retry Retry, pick Picker, dial Dialer[T]) *Reacher[T] {
	return &Reacher[T]{retry: retry, pick: pick, dial: dial}
}

// Now is the service, at whichever node currently answers for it.
//
// The value is valid for this call and is not held: the routing answer is
// re-read every time, so a caller that kept one would keep whichever node
// answered the first time, forever.
//
// A SERVICE NOBODY SERVES YET IS WAITED FOR, by the reacher's Retry: a node that
// starts before the service it calls asks again until one serves it, here or
// elsewhere, or the retry runs out, and then says why.
func (r *Reacher[T]) Now(ctx context.Context) (T, error) {
	return r.now(ctx, r.retry.start())
}

// Try is Now without the wait: one attempt, for a caller that already holds an
// answer it would rather keep than wait for a newer one.
func (r *Reacher[T]) Try(ctx context.Context) (T, error) { return r.once(ctx) }

func (r *Reacher[T]) now(ctx context.Context, b *backoff) (T, error) {
	for {
		v, err := r.once(ctx)
		if err == nil || ctx.Err() != nil || !b.wait(ctx) {
			return v, err
		}
	}
}

// Do calls fn with the service, and again on another attempt while the call never
// reached it: a node found before it began answering, or gone since it was found.
// A call that reached the service is never repeated, whatever it answered.
func (r *Reacher[T]) Do(ctx context.Context, fn func(T) error) error {
	b := r.retry.start()
	for {
		v, err := r.now(ctx, b)
		if err != nil {
			return err
		}
		err = fn(v)
		if err == nil || !Unreached(err) || ctx.Err() != nil {
			return err
		}
		r.mu.Lock()
		r.release()
		r.mu.Unlock()
		if !b.wait(ctx) {
			return err
		}
	}
}

// Repeat calls fn with the service as Do does, and asks it again while w says its
// failure is one to ask again, within the reacher's Retry as Retry.Repeat bounds it:
// how a read, or a write carrying an id, is made. fn is handed the context its call
// runs under.
func (r *Reacher[T]) Repeat(ctx context.Context, w Repeatable, fn func(context.Context, T) error) error {
	return r.retry.Repeat(ctx, w, func(ctx context.Context) error {
		return r.Do(ctx, func(v T) error { return fn(ctx, v) })
	})
}

func (r *Reacher[T]) once(ctx context.Context) (T, error) {
	// A CALLER THAT HAS ALREADY GONE GETS NO STREAM. Everything below may
	// dial, and a dial for a context that is done is a stream opened for an
	// answer nobody will read.
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	at, err := r.pick.Pick(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	return r.clientAt(at)
}

// At is the peer this reacher currently holds a client to, and whether it holds
// one at all.
func (r *Reacher[T]) At() (peer.ID, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.at, r.held
}

// Close releases whatever was dialled.
//
// It does not end the reacher: a Now after it opens a new client, which is what
// makes it safe to close a reach that a still-running node may use again.
func (r *Reacher[T]) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.release()
}

// clientAt is the stream to one node's service, kept for as long as that node
// stays the routing answer — so a read on the request path is not a dial on the
// request path.
func (r *Reacher[T]) clientAt(at peer.ID) (T, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.held && r.at == at {
		return r.client, nil
	}

	// THE ANSWER MOVED, so what was dialled for the previous one goes with it.
	// Its error is dropped rather than failing this call: the caller asked to
	// reach a service, and a stream to a node that is no longer the answer
	// failing to close is not that caller's problem.
	r.release()

	c, err := r.dial.Dial(at)
	if err != nil {
		var zero T
		return zero, err
	}
	r.client, r.at, r.held = c, at, true
	return c, nil
}

// release drops the held client. The caller holds mu.
func (r *Reacher[T]) release() error {
	if !r.held {
		return nil
	}

	c := r.client
	var zero T
	r.client, r.at, r.held = zero, "", false
	return closeValue(c)
}

// closeValue closes what `dial` returned, whichever shape its Close has.
//
// A GENERATED CLIENT'S Close IS NOT ONE SIGNATURE. connect clients wrapping a
// stream close without answering, others answer with an error, and a T that
// closes in neither way — a bare interface a caller narrowed — is left alone
// rather than refused. The alternative would be a constraint forcing every
// caller to wrap its client in an adapter to satisfy this file.
func closeValue[T any](v T) error {
	switch c := any(v).(type) {
	case interface{ Close() error }:
		return c.Close()
	case interface{ Close() }:
		c.Close()
	}
	return nil
}
