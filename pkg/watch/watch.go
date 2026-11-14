// Package watch is a service's half of its readers' caches: a session per reader,
// and an index from each key to the sessions it is bound to. A read sent with a
// session binds what it read to it; a change names the key on its sessions once and
// releases it, so a reader keeps what it read until it is told, and asks again only
// then.
package watch

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
)

// Watches is every session open on one service.
type Watches[K comparable] struct {
	max int

	mu       sync.Mutex
	sessions map[string]*Session[K]
	bound    map[K]map[*Session[K]]bool
}

// New is watches whose sessions each hold at most max keys bound at once.
func New[K comparable](max int) *Watches[K] {
	return &Watches[K]{max: max, sessions: map[string]*Session[K]{}, bound: map[K]map[*Session[K]]bool{}}
}

// Session is one reader's: the keys bound to it, and those changed since it was
// last told.
type Session[K comparable] struct {
	ID string

	mu      sync.Mutex
	held    map[K]bool
	changed map[K]bool
	wake    chan struct{}
}

// Open is a new session.
func (w *Watches[K]) Open() (*Session[K], error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	s := &Session[K]{ID: hex.EncodeToString(raw), held: map[K]bool{}, changed: map[K]bool{}, wake: make(chan struct{}, 1)}
	w.mu.Lock()
	w.sessions[s.ID] = s
	w.mu.Unlock()
	return s, nil
}

// Close ends a session and releases everything bound to it.
func (w *Watches[K]) Close(s *Session[K]) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.sessions, s.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.held {
		delete(w.bound[key], s)
		if len(w.bound[key]) == 0 {
			delete(w.bound, key)
		}
	}
	clear(s.held)
}

// Bind ties key to the session named id. It is false when there is no such session
// or it holds all it may, and what was read is then kept by nobody.
func (w *Watches[K]) Bind(id string, key K) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, ok := w.sessions[id]
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.held[key] && len(s.held) >= w.max {
		return false
	}
	s.held[key] = true
	if w.bound[key] == nil {
		w.bound[key] = map[*Session[K]]bool{}
	}
	w.bound[key][s] = true
	return true
}

// Bound is every key bound to a session now.
func (w *Watches[K]) Bound() []K {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]K, 0, len(w.bound))
	for key := range w.bound {
		out = append(out, key)
	}
	return out
}

// Fire names key on every session it is bound to, and releases it from them.
func (w *Watches[K]) Fire(key K) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for s := range w.bound[key] {
		s.mu.Lock()
		delete(s.held, key)
		s.changed[key] = true
		s.mu.Unlock()
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	delete(w.bound, key)
}

// Wake is ready when something bound to the session changed.
func (s *Session[K]) Wake() <-chan struct{} { return s.wake }

// Take is what changed since the session was last told.
func (s *Session[K]) Take() []K {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]K, 0, len(s.changed))
	for key := range s.changed {
		out = append(out, key)
	}
	clear(s.changed)
	return out
}
