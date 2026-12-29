package protocolcache

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// cache.go is the readers' half: answers a node caches, found or absent, until the
// service says what they were read from changed.
//
// AN ANSWER IS CACHED ONLY IF THE NODE THAT GAVE IT IS WATCHING IT. A read names a
// session and an entry; the answer is cached when it comes back bound, and dropped when
// that session names the entry, ends, or stops beating. A node that answered from a
// replica behind the others is told of the change when it merges it, because it is
// the node watching. With no session the answer is cached briefly, and only until a
// session goes live.

// Read is one kind of question a reader caches the answer to, asked of a node of the
// service. A read is its own key.
type Read[N Node, V any] interface {
	comparable
	From(ctx context.Context, n N, b Bind) (V, bool, error)
}

// CacheLimits bound one kind of cached answer.
type CacheLimits struct {
	// Max is how many answers are cached: past it the oldest still cached is let go.
	Max int
	// Watched is how long a watched answer is cached at most: a node that never says
	// otherwise is still asked again this often.
	Watched time.Duration
	// Unwatched is how long an answer no session watches is cached.
	Unwatched time.Duration
}

// DefaultCacheLimits are one kind of answer's bounds when a reader sets none.
var DefaultCacheLimits = CacheLimits{Max: 1 << 14, Watched: 10 * time.Minute, Unwatched: 5 * time.Second}

// Changed is a reader told an answer it caches changed, or lost the session that
// watched it: what it read is to be read again. It is told on the session's
// goroutine, so it must not block.
type Changed interface {
	Changed()
}

// Cache is the answers a reader caches of one kind of read.
type Cache[N Node, R Read[N, V], V any] struct {
	w       *Watcher[N]
	limits  CacheLimits
	answers Answers
	now     func() time.Time
	told    atomic.Pointer[Changed]

	cached sync.Map // R -> *answer[N, R, V]

	// mu guards order, held, telling and each answer's counted. order is the answers
	// counted against Max, oldest first, with some already let go among them until
	// they are passed over or swept out. telling is how many sessions going live let
	// answers go and have yet to tell the reader.
	mu      sync.Mutex
	order   []*answer[N, R, V]
	held    int
	telling int
}

// answer is one cached answer. Everything but stale, forgotten and counted is written
// before done closes and read after.
type answer[N Node, R Read[N, V], V any] struct {
	r    R
	in   *Cache[N, R, V]
	done chan struct{}
	// ready says everything done guards is written, without receiving from done: a
	// receive takes the channel's lock even once closed, and every request reads a
	// cached answer.
	ready atomic.Bool
	value V
	err   error
	at    time.Time
	// ok is an answer, found or absent, rather than a failure to look.
	ok bool
	// kept: it was cached as it landed. A Get that waited on it hands on only one kept.
	kept bool
	// s is the session watching it, nil for an answer cached unwatched; sessions is
	// how many had gone live when it was read.
	s        *watchSession[N]
	sessions uint64
	entry    uint64
	stale    atomic.Bool
	// forgotten: Forget let it go while it was read, and its load releases it.
	forgotten atomic.Bool
	// counted: it is cached and counts against Max.
	counted bool
}

// NewCache is the answers cached through w, bounded by limits, caching what answers
// says may be cached.
func NewCache[N Node, R Read[N, V], V any](w *Watcher[N], limits CacheLimits, answers Answers) *Cache[N, R, V] {
	k := &Cache[N, R, V]{w: w, limits: limits, answers: answers, now: time.Now}
	w.cache(k)
	return k
}

func (k *Cache[N, R, V]) answer(err error) bool {
	return err == nil || (k.answers != nil && k.answers.Answer(err))
}

// Get is r's answer, cached or read.
func (k *Cache[N, R, V]) Get(ctx context.Context, r R) (V, error) {
	if held, ok := k.cached.Load(r); ok {
		a := held.(*answer[N, R, V])
		if err := a.wait(ctx); err != nil {
			var zero V
			return zero, err
		}
		if k.fresh(a, k.now()) {
			return a.value, a.err
		}
		k.drop(a)
	}

	a := &answer[N, R, V]{r: r, in: k, done: make(chan struct{})}
	if held, loaded := k.cached.LoadOrStore(r, a); loaded {
		// Somebody else is reading it: their answer is ours if the cache kept it.
		other := held.(*answer[N, R, V])
		if err := other.wait(ctx); err != nil {
			var zero V
			return zero, err
		}
		if other.kept && !other.stale.Load() {
			return other.value, other.err
		}
		return k.uncached(ctx, r)
	}
	k.load(ctx, a)
	return a.value, a.err
}

// Forget drops r's answer, cached or not.
func (k *Cache[N, R, V]) Forget(r R) {
	held, ok := k.cached.Load(r)
	if !ok {
		return
	}
	// Until it is ready, where an answer is bound is its load's to write: the load
	// lets it go when it lands, and this only once it has.
	a := held.(*answer[N, R, V])
	a.forgotten.Store(true)
	k.cached.CompareAndDelete(r, a)
	if a.ready.Load() {
		k.drop(a)
	}
}

func (a *answer[N, R, V]) wait(ctx context.Context) error {
	if a.ready.Load() {
		return nil
	}
	select {
	case <-a.done:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (k *Cache[N, R, V]) fresh(a *answer[N, R, V], now time.Time) bool {
	if !a.ok || a.stale.Load() || !k.holds(a) {
		return false
	}
	if a.s == nil {
		return now.Sub(a.at) < k.limits.Unwatched && a.sessions == k.w.sessions.Load()
	}
	return !a.s.dead.Load() && now.Sub(a.at) < k.limits.Watched
}

// holds is whether a is what the cache holds for its read. One it let go as it landed,
// or never kept, is handed on by no Get but the one that read it.
func (k *Cache[N, R, V]) holds(a *answer[N, R, V]) bool {
	held, ok := k.cached.Load(a.r)
	return ok && held == a
}

// load reads a's answer and caches it as far as it may be cached.
func (k *Cache[N, R, V]) load(ctx context.Context, a *answer[N, R, V]) {
	defer func() {
		a.ready.Store(true)
		close(a.done)
	}()

	a.sessions = k.w.sessions.Load()
	s := k.w.pick()
	var b Bind
	if s != nil {
		a.entry = k.w.ids.Add(1)
		if s.hold(a.entry, a) {
			a.s, b = s, Bind{session: s.id, entry: a.entry}
		} else {
			s = nil
		}
	}
	n, err := k.w.nodeFor(ctx, s)
	if err != nil {
		a.err = err
		k.cached.CompareAndDelete(a.r, a)
		return
	}

	value, bound, err := a.r.From(ctx, n, b)
	a.value, a.err, a.at = value, err, k.now()
	if !k.answer(err) {
		// No answer: nothing to cache, and the node bound nothing.
		if s != nil {
			s.release(a.entry)
		} else {
			k.w.failedThrough(n)
		}
		k.cached.CompareAndDelete(a.r, a)
		return
	}
	a.ok = true
	if s != nil && !bound {
		// Read on a live session whose node would not bind it: nobody watches it, and
		// only an answer read with no session is cached unwatched.
		s.release(a.entry)
		k.cached.CompareAndDelete(a.r, a)
		return
	}
	if a.stale.Load() {
		// Told before it was read back: it is the answer of a moment already past.
		k.cached.CompareAndDelete(a.r, a)
		return
	}
	k.admit(a)
	// A SESSION THAT WENT LIVE WHILE THIS WAS READ unwatched passed it by: the reader
	// is told here instead, to read it again, watched, even one that forgot it as it
	// landed, since the Get hands it on all the same. It is counted before this
	// looks, so a session counted after the look finds it counted, lets it go and
	// tells the reader itself.
	a.ready.Store(true)
	passed := a.s == nil && a.sessions != k.w.sessions.Load()
	if passed || a.forgotten.Load() {
		k.drop(a)
	}
	if to := k.told.Load(); passed && to != nil {
		(*to).Changed()
	}
}

// uncached reads r without caching it: an answer somebody else read changed before it
// could be handed on.
func (k *Cache[N, R, V]) uncached(ctx context.Context, r R) (V, error) {
	n, err := k.w.nodeFor(ctx, nil)
	if err != nil {
		var zero V
		return zero, err
	}
	v, _, err := r.From(ctx, n, Bind{})
	return v, err
}

// admit counts a cached answer against Max, letting go of the oldest still cached
// past it. One told changed, forgotten, or passed unwatched by a session going live
// before it is counted is not cached at all.
func (k *Cache[N, R, V]) admit(a *answer[N, R, V]) {
	// One admit lets go of one answer at most.
	var one [1]*answer[N, R, V]
	evicted := one[:0]
	k.mu.Lock()
	if a.stale.Load() || a.forgotten.Load() || (a.s == nil && a.sessions != k.w.sessions.Load()) {
		k.mu.Unlock()
		return
	}
	a.counted, a.kept = true, true
	k.held++
	k.order = append(k.order, a)
	for k.held > k.limits.Max && len(k.order) > 0 {
		old := k.order[0]
		k.order[0] = nil
		k.order = k.order[1:]
		if old.counted {
			old.counted = false
			k.held--
			evicted = append(evicted, old)
		}
	}
	// Those let go some other way are swept out once they outnumber the held.
	if len(k.order) > 2*k.held+64 {
		kept := k.order[:0]
		for _, held := range k.order {
			if held.counted {
				kept = append(kept, held)
			}
		}
		clear(k.order[len(kept):])
		k.order = kept
	}
	k.mu.Unlock()
	for _, old := range evicted {
		k.drop(old)
	}
}

// uncount stops a counting against Max.
func (k *Cache[N, R, V]) uncount(a *answer[N, R, V]) {
	k.mu.Lock()
	if a.counted {
		a.counted = false
		k.held--
	}
	k.mu.Unlock()
}

// drop lets a go: uncached, and released on its session if it is still bound there.
// A dying session keeps it, to tell the reader of it as it dies.
func (k *Cache[N, R, V]) drop(a *answer[N, R, V]) {
	k.uncount(a)
	k.cached.CompareAndDelete(a.r, a)
	if a.s != nil && !a.s.dead.Load() && a.s.release(a.entry) {
		a.s.forgetLater(a.entry)
	}
}

// changed is the node's word that a's answer changed: it is already released there.
func (a *answer[N, R, V]) changed() {
	a.stale.Store(true)
	a.in.uncount(a)
	a.in.cached.CompareAndDelete(a.r, a)
	if to := a.in.told.Load(); to != nil {
		(*to).Changed()
	}
}

// Tell has to told whenever an answer cached here changes, and when a session goes
// live while an answer is cached that none watched, which may have changed unseen.
func (k *Cache[N, R, V]) Tell(to Changed) { k.told.Store(&to) }

// wentLive lets go of every answer cached unwatched, which a session live now would
// have watched, and tells the reader to read them again. A session going live while
// another's telling is under way tells the reader too, so neither returns before the
// reader is told of what either let go.
func (k *Cache[N, R, V]) wentLive() {
	passed := false
	k.mu.Lock()
	for _, a := range k.order {
		if a.counted && a.s == nil {
			a.counted = false
			k.held--
			k.cached.CompareAndDelete(a.r, a)
			passed = true
		}
	}
	tell := passed || k.telling > 0
	if passed {
		k.telling++
	}
	k.mu.Unlock()
	if to := k.told.Load(); tell && to != nil {
		(*to).Changed()
	}
	if passed {
		k.mu.Lock()
		k.telling--
		k.mu.Unlock()
	}
}

// Held is every read with a value cached: an answer read, not one still being read,
// one that failed or one gone stale.
func (k *Cache[N, R, V]) Held() []R {
	var out []R
	k.cached.Range(func(_, held any) bool {
		a := held.(*answer[N, R, V])
		if a.ready.Load() && a.ok && a.err == nil && !a.stale.Load() {
			out = append(out, a.r)
		}
		return true
	})
	return out
}

// Watched is how many answers are cached bound to a session still live, each of
// which goes when that session ends.
func (k *Cache[N, R, V]) Watched() int {
	n := 0
	k.cached.Range(func(_, held any) bool {
		a := held.(*answer[N, R, V])
		if a.ready.Load() && a.ok && a.err == nil && !a.stale.Load() && a.s != nil && !a.s.dead.Load() {
			n++
		}
		return true
	})
	return n
}

// Len is how many answers are cached, for a test and an operator.
func (k *Cache[N, R, V]) Len() int {
	n := 0
	k.cached.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}
