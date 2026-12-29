package rpc

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
)

// Retry is how a client waits for a service that cannot be reached yet: one that
// no node is found serving, or whose node was found before it began answering. The
// pause between attempts starts at First and doubles up to Max, and a call gives up
// For after it began. A zero field is its default.
//
// It is the node's, one for every client on it, so it is set once in the node's
// config rather than per service.
type Retry struct {
	First time.Duration `yaml:"first,omitempty"`
	Max   time.Duration `yaml:"max,omitempty"`
	For   time.Duration `yaml:"for,omitempty"`
}

// The defaults: a quarter second, doubling to two seconds, for half a minute, which
// is longer than a node takes to start its services.
const (
	DefaultRetryFirst = 250 * time.Millisecond
	DefaultRetryMax   = 2 * time.Second
	DefaultRetryFor   = 30 * time.Second
)

// Keeper keeps a value for as long as a node lives: a peer.Node.
type Keeper interface {
	Keep(key, v any) any
}

type retryKey struct{}

type retrying struct{ r atomic.Pointer[Retry] }

// SetRetry is how every client on node waits from now on.
func SetRetry(node Keeper, r Retry) {
	node.Keep(retryKey{}, &retrying{}).(*retrying).r.Store(&r)
}

// RetryOf is how every client on node waits: what SetRetry said, else the defaults.
func RetryOf(node Keeper) Retry {
	if r := node.Keep(retryKey{}, &retrying{}).(*retrying).r.Load(); r != nil {
		return *r
	}
	return Retry{}
}

// Defaults is r with every zero field its default.
func (r Retry) Defaults() Retry {
	if r.First == 0 {
		r.First = DefaultRetryFirst
	}
	if r.Max == 0 {
		r.Max = DefaultRetryMax
	}
	if r.For == 0 {
		r.For = DefaultRetryFor
	}
	return r
}

// Check refuses a retry no client could follow.
func (r Retry) Check() error {
	switch {
	case r.First < 0 || r.Max < 0 || r.For < 0:
		return fmt.Errorf("rpc: retry %+v: a negative duration", r)
	case r.First > 0 && r.Max > 0 && r.First > r.Max:
		return fmt.Errorf("rpc: retry first %s exceeds max %s", r.First, r.Max)
	}
	return nil
}

// Do calls fn until it succeeds, pausing between attempts as r says, for as long as
// r allows and ctx lasts: how a service waits on startup for something another node
// provides. The last error is returned when fn never succeeds.
func (r Retry) Do(ctx context.Context, fn func() error) error {
	b := r.start()
	for {
		err := fn()
		if err == nil || !b.wait(ctx) {
			return err
		}
	}
}

// Repeatable is a kind of write carrying an id: it says which failures of one are
// asked again under that id. Each service's is its own, since only it knows which of
// its answers leave the write's outcome unknown.
type Repeatable interface {
	Again(err error) bool
}

// Repeat calls fn, a write carrying one id or a read, until it succeeds or fails in a
// way w does not ask again, pausing as r says, for as long as r allows and ctx lasts.
// The last error is returned when fn never succeeds.
//
// It asks again for no longer than DefaultRetryFor, whatever r says: the node serving
// the write keeps an id at least that long after it ran, and cannot read the caller's
// bound. Each call after the first is handed a context that ends there, so nothing
// within one, such as a reacher waiting for its node, reaches the node later; a call the
// bound cuts short leaves the answer before it as the one returned. The first carries
// an id no node has seen yet, and runs for as long as ctx lets it.
func (r Retry) Repeat(ctx context.Context, w Repeatable, fn func(context.Context) error) error {
	r = r.Defaults()
	r.For = min(r.For, DefaultRetryFor)
	b := r.start()
	err := fn(ctx)
	if err == nil || !w.Again(err) {
		return err
	}
	again, cancel := context.WithDeadline(ctx, b.deadline)
	defer cancel()
	for b.wait(again) {
		last := fn(again)
		if last != nil && again.Err() != nil && ctx.Err() == nil {
			break
		}
		if err = last; err == nil || !w.Again(err) {
			break
		}
	}
	return err
}

// Reads are calls that change nothing, as Retry.Repeat asks them: running one twice
// runs nothing twice, so one is asked again whenever it brought no answer and asking
// again may bring one.
type Reads struct{}

// Again reports whether a read is asked again: one that never reached its service,
// one whose answer was lost on the way back, or one the service answered Unavailable.
func (Reads) Again(err error) bool {
	return Unreached(err) || Lost(err) || connect.CodeOf(err) == connect.CodeUnavailable
}

// LostReads are reads whose caller goes elsewhere while the service cannot be
// asked: asked again only when the answer was lost, since waiting for a service out
// of reach would only hold the caller up.
type LostReads struct{}

func (LostReads) Again(err error) bool { return Lost(err) }

// Getter answers a query, such as a cache of another service's answers.
type Getter[Q, A any] interface {
	Get(context.Context, Q) (A, error)
}

// Read is g's answer to q, asked again as w says within r.
func Read[Q, A any](ctx context.Context, r Retry, w Repeatable, g Getter[Q, A], q Q) (A, error) {
	var out A
	err := r.Repeat(ctx, w, func(ctx context.Context) error {
		var err error
		out, err = g.Get(ctx, q)
		return err
	})
	return out, err
}

// backoff is one call's pauses.
type backoff struct {
	next     time.Duration
	max      time.Duration
	deadline time.Time
}

func (r Retry) start() *backoff {
	r = r.Defaults()
	return &backoff{next: r.First, max: r.Max, deadline: time.Now().Add(r.For)}
}

// wait pauses before the next attempt, and says false when the call has run out of
// time or its caller has gone.
func (b *backoff) wait(ctx context.Context) bool {
	pause := b.next
	if left := time.Until(b.deadline); left <= 0 {
		return false
	} else if pause > left {
		pause = left
	}
	b.next = min(2*b.next, b.max)
	select {
	case <-ctx.Done():
		return false
	case <-time.After(pause):
		return true
	}
}

// unreached is a call that never reached the service: its stream could not be
// opened, because the peer could not be dialled or does not speak the protocol yet.
// Nothing ran, so it is always safe to try again.
type unreached struct{ err error }

func (u unreached) Error() string { return "rpc: the service was not reached: " + u.err.Error() }
func (u unreached) Unwrap() error { return u.err }

// Unreached reports whether err is a call that never reached its service.
func Unreached(err error) bool {
	var u unreached
	return errors.As(err, &u)
}

// lost is a call whose request was written to its service and whose answer did not
// come back whole: the conn under it failed after the request went, before the
// answer's headers came or while its body was read. The service may have run it, so
// it is asked again only where running it twice is safe: a read, or a write whose id
// the service remembers.
type lost struct{ err error }

func (l lost) Error() string { return "rpc: the answer was lost: " + l.err.Error() }
func (l lost) Unwrap() error { return l.err }

// Lost reports whether err is a call whose answer was lost after its request reached,
// or may have reached, its service. It is never Unreached: one means nothing ran, the
// other that something may have.
func Lost(err error) bool {
	var l lost
	return errors.As(err, &l)
}
