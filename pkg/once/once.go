// Package once remembers what a write under a caller's id came to, so a caller that
// lost the answer and asks again with the same id is answered instead of writing
// twice.
//
// It is one node's memory, in its process: an id is known to the node that ran it,
// for as long as the Writes keeps it, and not past a restart. A repeat that reaches
// another node is a new write there.
package once

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Writes runs each id's write until an attempt succeeds, then answers that attempt
// to every later call with the id while it keeps the id. Attempts of one id run one at
// a time, and each is handed the value the one before it returned, failed or not, so
// a write left part done is finished rather than begun again. An id is kept For after
// its last attempt ended; the zero Writes keeps none past its attempt.
type Writes[T any] struct {
	For time.Duration

	mu    sync.Mutex
	held  map[string]*write[T]
	ended []ending
}

// write is one id: the attempt running, if one is, and the last one's value.
type write[T any] struct {
	running chan struct{}
	last    T
	done    bool
	until   time.Time
}

// ending is when an id's attempt ended, in the order they ended: a later attempt of
// the id moves its until, which makes this one stale.
type ending struct {
	id    string
	until time.Time
}

// Do answers id's write: the value of its attempt that succeeded, once one has, and
// otherwise what a new attempt makes of the last one's value. A call finding an
// attempt of id running waits for it, as long as ctx lets it.
func (w *Writes[T]) Do(ctx context.Context, id string, attempt func(last T) (T, error)) (T, error) {
	for {
		w.mu.Lock()
		w.forget(time.Now())
		h := w.held[id]
		if h == nil {
			if w.held == nil {
				w.held = make(map[string]*write[T])
			}
			h = &write[T]{}
			w.held[id] = h
		}
		if h.done {
			v := h.last
			w.mu.Unlock()
			return v, nil
		}
		if running := h.running; running != nil {
			w.mu.Unlock()
			select {
			case <-running:
				continue
			case <-ctx.Done():
				var zero T
				return zero, ctx.Err()
			}
		}
		h.running = make(chan struct{})
		last := h.last
		w.mu.Unlock()

		return w.run(id, h, last, attempt)
	}
}

// errUnfinished is an attempt that never returned, because it panicked.
var errUnfinished = errors.New("once: the attempt did not return")

func (w *Writes[T]) run(id string, h *write[T], last T, attempt func(T) (T, error)) (v T, err error) {
	v, err = last, errUnfinished
	defer func() {
		w.mu.Lock()
		running := h.running
		h.running, h.last, h.done = nil, v, err == nil
		h.until = time.Now().Add(w.For)
		w.ended = append(w.ended, ending{id: id, until: h.until})
		w.mu.Unlock()
		close(running)
	}()
	return attempt(last)
}

// forget drops the ids whose last attempt ended For ago. The caller holds mu.
func (w *Writes[T]) forget(now time.Time) {
	n := 0
	for ; n < len(w.ended) && !now.Before(w.ended[n].until); n++ {
		e := w.ended[n]
		if h := w.held[e.id]; h != nil && h.running == nil && h.until.Equal(e.until) {
			delete(w.held, e.id)
		}
	}
	w.ended = w.ended[n:]
}
