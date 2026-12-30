package protocolcache

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
)

// watcher.go keeps a reader's sessions: one on each of several nodes of a service, so
// no one node is what every cached answer rests on.
//
// A SESSION THAT ENDS TAKES ITS ANSWERS WITH IT, and no other session's. The watcher
// then opens one on another node. A session that misses three beats is ended: a
// stream can stay open to a node that no longer answers on it.

// Stream is a session's events as a reader receives them.
type Stream interface {
	Receive() bool
	Msg() *protocolcachev1.WatchEvent
	Err() error
}

// Node is one node of a service a reader reads through: the service's own client,
// whose Watch and Forget open and release sessions there.
type Node interface {
	Watch(ctx context.Context) (Stream, error)
	Forget(ctx context.Context, session string, entries []uint64) error
	Close() error
}

// Nodes is where a reader finds the nodes of a service, or why it found none, and
// how it reaches one.
type Nodes[N Node] interface {
	Found() ([]libp2ppeer.ID, error)
	Dial(id libp2ppeer.ID) (N, error)
}

// Retrying is nodes a read waits for when it finds none, by Retry: the reader's
// node's rpc.RetryOf, as every client on it waits for a service nobody serves yet.
// A read through nodes that are not Retrying fails at once, as a hint does whose
// every caller has an answer of its own when the service cannot be asked.
type Retrying interface {
	Retry() rpc.Retry
}

// Bind is the session and entry a read binds its answer to; the zero Bind binds
// nothing.
type Bind struct {
	session string
	entry   uint64
}

// On names b on a request's headers.
func (b Bind) On(h http.Header) {
	if b.session != "" {
		h.Set(SessionHeader, b.session)
		h.Set(EntryHeader, strconv.FormatUint(b.entry, 10))
	}
}

// WasBound reads a service's mark that it bound an answer, on a response's headers
// or a refusal's metadata.
func WasBound(h http.Header, err error) bool {
	if err != nil {
		var ce *connect.Error
		return errors.As(err, &ce) && ce.Meta().Get(BoundHeader) == "1"
	}
	return h.Get(BoundHeader) == "1"
}

// WatcherLimits shape a reader's sessions.
type WatcherLimits struct {
	// Sessions is how many nodes a reader watches through at once.
	Sessions int
	// Retry is the longest a node a session could not be opened on, or that ended one,
	// is passed over. Its first failure passes it over for a fiftieth of that, each
	// failure after it for twice as long as the last, so one fault costs a reader its
	// watch for moments and a node that keeps failing is asked no more than once a
	// Retry.
	Retry time.Duration
	// Misses is how many beats a session may miss before it is ended.
	Misses int
	// Forget is how often releases of evicted answers are sent.
	Forget time.Duration
	// Open bounds opening a session.
	Open time.Duration
}

// DefaultWatcherLimits are a reader's sessions' shape when it sets none.
var DefaultWatcherLimits = WatcherLimits{Sessions: 2, Retry: 5 * time.Second, Misses: 3, Forget: 100 * time.Millisecond, Open: 10 * time.Second}

// ErrUnreached is a read no node of the service could be reached for.
var ErrUnreached = errors.New("protocolcache: no node of the service could be reached")

var errSessionNotOpened = errors.New("protocolcache: the session did not open")

// Watcher is a reader's sessions on the nodes of one service.
type Watcher[N Node] struct {
	from   Nodes[N]
	limits WatcherLimits

	ids atomic.Uint64
	rr  atomic.Uint64
	// sessions counts sessions that went live: an answer cached unwatched is cached
	// only until one does, since then it can be watched.
	sessions atomic.Uint64

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	start  sync.Once

	mu          sync.Mutex
	caches      []wentLive
	live        []*watchSession[N]
	opening     map[libp2ppeer.ID]bool
	failed      map[libp2ppeer.ID]failure
	fallback    N
	hasFallback bool
	closed      bool
}

// NewWatcher is a reader's sessions on the nodes from finds, shaped by limits.
func NewWatcher[N Node](from Nodes[N], limits WatcherLimits) *Watcher[N] {
	ctx, cancel := context.WithCancel(context.Background())
	return &Watcher[N]{
		from: from, limits: limits, ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, 1), opening: map[libp2ppeer.ID]bool{}, failed: map[libp2ppeer.ID]failure{},
	}
}

// failure is the last time a node failed a session, and how long it is passed over
// for it.
type failure struct {
	at    time.Time
	pause time.Duration
}

// failedOn passes id over after it failed a session at now: briefly the first time,
// twice as long as the last time while it keeps failing, up to Retry. A node that has
// held a session longer than Retry since it last failed starts brief again. The
// caller holds w.mu.
func (w *Watcher[N]) failedOn(id libp2ppeer.ID, now time.Time) {
	pause := max(w.limits.Retry/50, time.Millisecond)
	if last, ok := w.failed[id]; ok && now.Sub(last.at) < last.pause+w.limits.Retry {
		pause = min(2*last.pause, w.limits.Retry)
	}
	w.failed[id] = failure{at: now, pause: pause}
	time.AfterFunc(pause, w.poke)
}

// poke has keep look for a session to open now.
func (w *Watcher[N]) poke() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// pick is a live session, the next in turn, or nil when none is.
func (w *Watcher[N]) pick() *watchSession[N] {
	w.start.Do(func() { go w.keep() })
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(w.live)
	for range n {
		s := w.live[int(w.rr.Add(1)%uint64(n))]
		if !s.dead.Load() {
			return s
		}
	}
	return nil
}

// Live is how many sessions are live now, for a test and an operator. It starts
// the watcher opening them, as a read does.
func (w *Watcher[N]) Live() int {
	w.start.Do(func() { go w.keep() })
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.live)
}

// nodeFor is the node a read goes through: the session's own, or, with none, any
// node of the service.
//
// A SERVICE NO NODE IS FOUND RUNNING YET IS WAITED FOR, through Retrying nodes, by
// the node's retry, as a client waits for one (rpc.Reacher): until one is found and
// dialled, the retry runs out, or the read or the watcher ends, and then it says why.
func (w *Watcher[N]) nodeFor(ctx context.Context, s *watchSession[N]) (N, error) {
	if s != nil {
		return s.node, nil
	}
	retrying, waits := w.from.(Retrying)
	if !waits {
		return w.anyNode()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(w.ctx, cancel)()
	var n N
	err := retrying.Retry().Do(ctx, func() error {
		var err error
		n, err = w.anyNode()
		return err
	})
	return n, err
}

// anyNode is the node a read with no session goes through, kept until a read through
// it could not look.
func (w *Watcher[N]) anyNode() (N, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hasFallback {
		return w.fallback, nil
	}
	var zero N
	ids, err := w.from.Found()
	if err != nil {
		return zero, err
	}
	for _, id := range ids {
		if n, err := w.from.Dial(id); err == nil {
			w.fallback, w.hasFallback = n, true
			return n, nil
		}
	}
	return zero, ErrUnreached
}

// failedThrough drops n as the fallback after a read through it could not look, so
// the next read tries another node.
func (w *Watcher[N]) failedThrough(n N) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hasFallback && any(w.fallback) == any(n) {
		var zero N
		w.fallback, w.hasFallback = zero, false
		n.Close()
	}
}

// Close ends every session and what was cached through it.
func (w *Watcher[N]) Close() {
	w.mu.Lock()
	w.closed = true
	live := w.live
	fallback, had := w.fallback, w.hasFallback
	var zero N
	w.live, w.fallback, w.hasFallback = nil, zero, false
	w.mu.Unlock()
	w.cancel()
	for _, s := range live {
		s.die()
	}
	if had {
		fallback.Close()
	}
}

// keep holds the watcher at its sessions, opening one whenever it is short.
func (w *Watcher[N]) keep() {
	tick := time.NewTicker(w.limits.Retry / 5)
	defer tick.Stop()
	for {
		w.top()
		select {
		case <-w.ctx.Done():
			return
		case <-w.wake:
		case <-tick.C:
		}
	}
}

func (w *Watcher[N]) top() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	want := w.limits.Sessions - len(w.live) - len(w.opening)
	if want <= 0 {
		return
	}
	used := map[libp2ppeer.ID]bool{}
	for _, s := range w.live {
		used[s.peer] = true
	}
	ids, err := w.from.Found()
	if err != nil {
		// No node is known yet: nothing to open a session on.
		return
	}
	now := time.Now()
	for _, id := range ids {
		if want == 0 {
			break
		}
		if f, ok := w.failed[id]; used[id] || w.opening[id] || ok && now.Sub(f.at) < f.pause {
			continue
		}
		w.opening[id] = true
		want--
		go w.open(id)
	}
}

// open opens a session on id and follows it until it ends.
func (w *Watcher[N]) open(id libp2ppeer.ID) {
	s, err := w.dial(id)
	w.mu.Lock()
	delete(w.opening, id)
	if err != nil || w.closed {
		w.failedOn(id, time.Now())
		w.mu.Unlock()
		if s != nil {
			s.die()
		}
		return
	}
	w.live = append(w.live, s)
	w.sessions.Add(1)
	caches := slices.Clone(w.caches)
	w.mu.Unlock()
	for _, k := range caches {
		k.wentLive()
	}

	go s.forgets(w.limits.Forget)
	s.follow(w.limits.Misses)

	w.mu.Lock()
	for i, held := range w.live {
		if held == s {
			w.live = append(w.live[:i], w.live[i+1:]...)
			break
		}
	}
	w.failedOn(id, time.Now())
	w.mu.Unlock()
	w.poke()
}

func (w *Watcher[N]) dial(id libp2ppeer.ID) (*watchSession[N], error) {
	n, err := w.from.Dial(id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(w.ctx)
	s := &watchSession[N]{peer: id, node: n, cancel: cancel, entries: map[uint64]subscriber{}}

	opened := make(chan error, 1)
	go func() {
		stream, err := n.Watch(ctx)
		if err != nil {
			opened <- err
			return
		}
		if !stream.Receive() {
			opened <- errors.Join(errSessionNotOpened, stream.Err())
			return
		}
		ready := stream.Msg().GetReady()
		if ready == nil || ready.GetSession() == "" {
			opened <- errSessionNotOpened
			return
		}
		s.id, s.beat, s.stream = ready.GetSession(), time.Duration(ready.GetBeatMs())*time.Millisecond, stream
		opened <- nil
	}()

	select {
	case err = <-opened:
	case <-time.After(w.limits.Open):
		err = errSessionNotOpened
	}
	if err != nil {
		s.die()
		return nil, err
	}
	return s, nil
}

// subscriber is a cached answer as its session holds it: called when what it was
// read from changed, or when the session watching it ended.
type subscriber interface{ changed() }

// wentLive is a cache told a session went live, so answers it cached unwatched can be
// read again, watched.
type wentLive interface{ wentLive() }

func (w *Watcher[N]) cache(k wentLive) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.caches = append(w.caches, k)
}

// watchSession is one session on one node.
type watchSession[N Node] struct {
	peer   libp2ppeer.ID
	node   N
	id     string
	beat   time.Duration
	stream Stream
	cancel context.CancelFunc
	dead   atomic.Bool
	ended  sync.Once
	heard  atomic.Int64

	mu      sync.Mutex
	entries map[uint64]subscriber
	forgot  []uint64
}

// hold records that entry is about to be read bound on this session, so a change
// told before the answer comes back still reaches it. It is false for a dead session.
func (s *watchSession[N]) hold(entry uint64, sub subscriber) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead.Load() {
		return false
	}
	s.entries[entry] = sub
	return true
}

// release lets entry go, saying whether it was still held.
func (s *watchSession[N]) release(entry uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, held := s.entries[entry]
	delete(s.entries, entry)
	return held
}

func (s *watchSession[N]) forgetLater(entry uint64) {
	s.mu.Lock()
	s.forgot = append(s.forgot, entry)
	s.mu.Unlock()
}

// forgets sends the releases of evicted answers, a batch at a time, until the
// session ends.
func (s *watchSession[N]) forgets(every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for !s.dead.Load() {
		<-tick.C
		s.mu.Lock()
		batch := s.forgot
		s.forgot = nil
		s.mu.Unlock()
		if len(batch) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), every*10)
			s.node.Forget(ctx, s.id, batch)
			cancel()
		}
	}
}

// follow reads the session until it ends, or until it misses its beats.
func (s *watchSession[N]) follow(misses int) {
	defer s.die()
	s.heard.Store(time.Now().UnixNano())
	if s.beat > 0 {
		go func() {
			tick := time.NewTicker(s.beat)
			defer tick.Stop()
			for !s.dead.Load() {
				<-tick.C
				if time.Since(time.Unix(0, s.heard.Load())) > time.Duration(misses)*s.beat {
					s.die()
					return
				}
			}
		}()
	}
	for s.stream.Receive() {
		s.heard.Store(time.Now().UnixNano())
		if c := s.stream.Msg().GetChanged(); c != nil {
			s.told(c.GetEntries())
		}
	}
}

func (s *watchSession[N]) told(entries []uint64) {
	s.mu.Lock()
	var told []subscriber
	for _, e := range entries {
		if k, ok := s.entries[e]; ok {
			told = append(told, k)
			delete(s.entries, e)
		}
	}
	s.mu.Unlock()
	for _, k := range told {
		k.changed()
	}
}

// die ends the session and everything cached through it. A second caller returns only
// once the first has let everything go.
func (s *watchSession[N]) die() {
	s.ended.Do(func() {
		s.dead.Store(true)
		s.cancel()
		s.mu.Lock()
		held := s.entries
		s.entries = map[uint64]subscriber{}
		s.mu.Unlock()
		for _, k := range held {
			k.changed()
		}
		s.node.Close()
	})
}
