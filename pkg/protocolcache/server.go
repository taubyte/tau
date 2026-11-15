package protocolcache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
)

// server.go is a service's half of its readers' caches: a session per reader, and an
// index from what an answer was read from to the entries holding it.
//
// A BINDING FIRES ONCE. A change to anything an entry was read from names the entry
// on its session and releases it; the reader drops the answer and binds afresh when
// it reads again. Nothing here caches an answer, so an entry costs only the keys it
// was read from.
//
// A CHANGE IS NEVER DROPPED SILENTLY. The database's observer hands keys to a bounded
// queue; one that cannot be queued drops every session instead, and a reader whose
// session ends drops what it bound there.

// The headers a read binds with: the session, the reader's entry, and the answer's
// mark that it was bound. A read without them is answered and cached by nobody.
const (
	SessionHeader = "Tau-Watch-Session"
	EntryHeader   = "Tau-Watch-Entry"
	BoundHeader   = "Tau-Watch-Bound"
)

// Limits bound one node's sessions.
type Limits struct {
	// Entries is how many entries one session holds bound at once.
	Entries int
	// Beat is how often a quiet session says it is there.
	Beat time.Duration
	// Flush is how long a change waits for others to share its message.
	Flush time.Duration
	// Batch is the most entries one message names.
	Batch int
	// Queue is how many committed changes may wait to be matched.
	Queue int
}

// DefaultLimits are a node's sessions' bounds when its service sets none.
var DefaultLimits = Limits{Entries: 1 << 16, Beat: 10 * time.Second, Flush: 20 * time.Millisecond, Batch: 1024, Queue: 1 << 14}

// Answers says which errors are answers a reader may cache, an absence, rather than
// a failure to look. A nil error is always one.
type Answers interface {
	Answer(err error) bool
}

// ErrSessionDropped ends a session whose bindings were released.
var ErrSessionDropped = errors.New("protocolcache: this session was dropped; what it bound is released")

type binding struct {
	s     *session
	entry uint64
}

// Server is every reader's session on one node of a service. The service carries
// them over its own transport: its Watch and Forget delegate here.
type Server struct {
	limits  Limits
	answers Answers
	changes chan string
	// lost is set when a change could not be queued; the matcher then drops every
	// session, since one of them may have needed it.
	lost atomic.Bool
	done chan struct{}
	stop sync.Once

	mu       sync.Mutex
	sessions map[string]*session
	keys     map[string]map[binding]struct{}
	prefixes map[string]map[binding]struct{}
}

// session is one reader's stream. Its fields other than id, wake and gone are
// guarded by Server.mu.
type session struct {
	id      string
	entries map[uint64]Depends
	pending []uint64
	dropped bool
	wake    chan struct{}
	gone    chan struct{}
}

// NewServer is a node's sessions, bounded by limits, binding the answers answers
// says a reader may cache.
func NewServer(limits Limits, answers Answers) *Server {
	s := &Server{
		limits:   limits,
		answers:  answers,
		changes:  make(chan string, limits.Queue),
		done:     make(chan struct{}),
		sessions: map[string]*session{},
		keys:     map[string]map[binding]struct{}{},
		prefixes: map[string]map[binding]struct{}{},
	}
	go s.match()
	return s
}

// Put and Delete are the database's observer, and a local write's: both only queue.
func (s *Server) Put(key string, _ []byte) { s.Changed(key) }
func (s *Server) Delete(key string)        { s.Changed(key) }

// Changed is key written: every entry read from it is named on its session.
func (s *Server) Changed(key string) {
	select {
	case s.changes <- key:
	default:
		s.lost.Store(true)
	}
}

// Reset releases every entry: what they were read from changed in a way no key
// names, as a database restored from a snapshot does.
func (s *Server) Reset() {
	s.lost.Store(true)
	select {
	case s.changes <- "":
	default:
	}
}

// Close ends every session.
func (s *Server) Close() { s.stop.Do(func() { close(s.done) }) }

func (s *Server) match() {
	for {
		select {
		case <-s.done:
			s.dropAll()
			return
		case key := <-s.changes:
			if s.lost.Swap(false) {
				s.dropAll()
				continue
			}
			s.fire(key)
		}
	}
}

// fire releases every entry read from key, naming it on its session.
func (s *Server) fire(key string) {
	if len(key) > 0 && key[0] == '/' {
		key = key[1:]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var fired []binding
	for b := range s.keys[key] {
		fired = append(fired, b)
	}
	// Every prefix a key falls under ends at one of its separators.
	for i := 0; i < len(key); i++ {
		if key[i] == '/' {
			for b := range s.prefixes[key[:i+1]] {
				fired = append(fired, b)
			}
		}
	}
	for _, b := range fired {
		d, ok := b.s.entries[b.entry]
		if !ok {
			continue
		}
		s.unbindLocked(b, d)
		b.s.pending = append(b.s.pending, b.entry)
		select {
		case b.s.wake <- struct{}{}:
		default:
		}
	}
}

// Watching says whether some session holds an answer a change to key would name.
func (s *Server) Watching(key string) bool {
	if len(key) > 0 && key[0] == '/' {
		key = key[1:]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.keys[key]) > 0 {
		return true
	}
	for i := 0; i < len(key); i++ {
		if key[i] == '/' && len(s.prefixes[key[:i+1]]) > 0 {
			return true
		}
	}
	return false
}

func (s *Server) open() *session {
	var id [16]byte
	rand.Read(id[:])
	ss := &session{id: hex.EncodeToString(id[:]), entries: map[uint64]Depends{}, wake: make(chan struct{}, 1), gone: make(chan struct{})}
	s.mu.Lock()
	s.sessions[ss.id] = ss
	s.mu.Unlock()
	return ss
}

// end releases everything ss holds.
func (s *Server) end(ss *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked(ss)
}

func (s *Server) dropAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ss := range s.sessions {
		s.dropLocked(ss)
	}
}

func (s *Server) dropLocked(ss *session) {
	if ss.dropped {
		return
	}
	ss.dropped = true
	for entry, d := range ss.entries {
		s.unbindLocked(binding{s: ss, entry: entry}, d)
	}
	delete(s.sessions, ss.id)
	close(ss.gone)
}

// named is the session and entry a request binds to, when it names a session this
// node holds.
func (s *Server) named(h http.Header) (*session, uint64, bool) {
	id := h.Get(SessionHeader)
	if id == "" {
		return nil, 0, false
	}
	entry, err := strconv.ParseUint(h.Get(EntryHeader), 10, 64)
	if err != nil {
		return nil, 0, false
	}
	ss, ok := s.find(id)
	return ss, entry, ok
}

func (s *Server) find(id string) (*session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.sessions[id]
	return ss, ok
}

// bind holds entry on everything d was read from, replacing what it held. It is
// false for a session gone or full.
func (s *Server) bind(ss *session, entry uint64, d Depends) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss.dropped {
		return false
	}
	b := binding{s: ss, entry: entry}
	if old, ok := ss.entries[entry]; ok {
		s.unbindLocked(b, old)
	} else if len(ss.entries) >= s.limits.Entries {
		return false
	}
	d = covered(d)
	for _, k := range d.Keys {
		add(s.keys, k, b)
	}
	for _, p := range d.Prefixes {
		add(s.prefixes, p, b)
	}
	ss.entries[entry] = d
	return true
}

// forget releases entries a reader no longer caches.
func (s *Server) forget(ss *session, entries ...uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range entries {
		if d, ok := ss.entries[entry]; ok {
			s.unbindLocked(binding{s: ss, entry: entry}, d)
		}
	}
}

func (s *Server) unbindLocked(b binding, d Depends) {
	for _, k := range d.Keys {
		remove(s.keys, k, b)
	}
	for _, p := range d.Prefixes {
		remove(s.prefixes, p, b)
	}
	delete(b.s.entries, b.entry)
}

// take is up to a message's worth of what ss has to be told.
func (s *Server) take(ss *session) []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := min(len(ss.pending), s.limits.Batch)
	out := ss.pending[:n:n]
	ss.pending = ss.pending[n:]
	if len(ss.pending) == 0 {
		ss.pending = nil
	}
	return out
}

func (s *Server) bound(ss *session) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(ss.entries)
}

func add(index map[string]map[binding]struct{}, at string, b binding) {
	held := index[at]
	if held == nil {
		held = map[binding]struct{}{}
		index[at] = held
	}
	held[b] = struct{}{}
}

func remove(index map[string]map[binding]struct{}, at string, b binding) {
	if held := index[at]; held != nil {
		delete(held, b)
		if len(held) == 0 {
			delete(index, at)
		}
	}
}

func (s *Server) answer(err error) bool {
	return err == nil || (s.answers != nil && s.answers.Answer(err))
}

// Bound answers read and, when the request names a session here, binds the answer to
// what it was read from. It reads, binds, and reads again until a read touches
// nothing the binding does not hold: a change after the binding then names the
// entry, and one before it is in the answer.
func Bound[T any](s *Server, h http.Header, read func() (T, Depends, error)) (T, bool, error) {
	ss, entry, ok := s.named(h)
	if !ok {
		v, _, err := read()
		return v, false, err
	}
	var held Depends
	for attempt := range 3 {
		v, d, err := read()
		if !s.answer(err) {
			s.forget(ss, entry)
			return v, false, err
		}
		if attempt > 0 && d.Within(held) {
			return v, true, err
		}
		held = union(held, d)
		if !s.bind(ss, entry, held) {
			return v, false, err
		}
	}
	s.forget(ss, entry)
	v, _, err := read()
	return v, false, err
}

// Marked is err carrying the mark that its absence was bound, which is all a reader
// reads it from.
func Marked(err error, bound bool) error {
	var ce *connect.Error
	if bound && errors.As(err, &ce) {
		ce.Meta().Set(BoundHeader, "1")
	}
	return err
}

// MarkedResponse is r carrying the mark that its answer was bound.
func MarkedResponse[T any](r *connect.Response[T], bound bool) *connect.Response[T] {
	if bound {
		r.Header().Set(BoundHeader, "1")
	}
	return r
}

// Events is a session's stream as a service sends it: its own Watch's stream.
type Events interface {
	Send(*protocolcachev1.WatchEvent) error
}

// Watch opens a session and tells it on stream, until the reader goes, which of its
// entries changed: what a service's own Watch does.
func (s *Server) Watch(ctx context.Context, stream Events) error {
	ss := s.open()
	defer s.end(ss)

	if err := stream.Send(&protocolcachev1.WatchEvent{Event: &protocolcachev1.WatchEvent_Ready{Ready: &protocolcachev1.WatchReady{
		Session: ss.id, MaxEntries: uint32(s.limits.Entries), BeatMs: uint32(s.limits.Beat.Milliseconds()),
	}}}); err != nil {
		return err
	}

	beat := time.NewTicker(s.limits.Beat)
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ss.gone:
			return connect.NewError(connect.CodeUnavailable, ErrSessionDropped)
		case <-beat.C:
			if err := stream.Send(&protocolcachev1.WatchEvent{Event: &protocolcachev1.WatchEvent_Beat{Beat: &protocolcachev1.WatchBeat{}}}); err != nil {
				return err
			}
		case <-ss.wake:
			// A change waits a moment for the ones that came with it.
			select {
			case <-time.After(s.limits.Flush):
			case <-ctx.Done():
				return nil
			}
			for entries := s.take(ss); len(entries) > 0; entries = s.take(ss) {
				if err := stream.Send(&protocolcachev1.WatchEvent{Event: &protocolcachev1.WatchEvent_Changed{Changed: &protocolcachev1.WatchChanged{Entries: entries}}}); err != nil {
					return err
				}
			}
		}
	}
}

// Forget releases entries a reader no longer caches: what a service's own Forget
// does.
func (s *Server) Forget(req *protocolcachev1.ForgetRequest) *protocolcachev1.ForgetResponse {
	if ss, ok := s.find(req.GetSession()); ok {
		s.forget(ss, req.GetEntries()...)
	}
	return &protocolcachev1.ForgetResponse{}
}
