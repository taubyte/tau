package protocolcache

import (
	"context"
	"errors"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
)

// held is r's answer as the cache holds it, if it does.
func held(c *tracedCache[keyRead], key string) (*answer[*node, keyRead, string], bool) {
	a, ok := c.cached.Load(keyRead{key: key})
	if !ok {
		return nil, false
	}
	return a.(*answer[*node, keyRead, string]), true
}

func TestAnAbsenceIsCachedUntilItsKeyIsWritten(t *testing.T) {
	f, w, c := cached(t, 1, watchedOnly)
	live(t, w, 1)

	_, err := c.Get(t.Context(), keyRead{key: "new"})
	require.ErrorIs(t, err, errAbsent)
	a, ok := held(c, "new")
	require.True(t, ok, "the absence is cached")
	require.NotNil(t, a.s, "and watched")

	// The budget is an hour: only the node's word can make the write visible.
	f.nodes[0].set("new", "v")
	require.Eventually(t, func() bool {
		v, err := c.Get(t.Context(), keyRead{key: "new"})
		return err == nil && v == "v"
	}, 10*time.Second, 10*time.Millisecond)
}

// told is a reader told each change of what it caches.
type told chan struct{}

func (t told) Changed() {
	select {
	case t <- struct{}{}:
	default:
	}
}

// A reader that asked to be told is told when an answer it caches changes, and reads
// the new one.
func TestAReaderIsToldAnAnswerChanged(t *testing.T) {
	f, w, c := cached(t, 1, watchedOnly)
	live(t, w, 1)
	changes := make(told, 1)
	c.Tell(changes)

	f.nodes[0].set("k", "v1")
	v, err := c.Get(t.Context(), keyRead{key: "k"})
	require.NoError(t, err)
	require.Equal(t, "v1", v)

	f.nodes[0].set("k", "v2")
	select {
	case <-changes:
	case <-time.After(10 * time.Second):
		t.Fatal("the reader was never told")
	}
	v, err = c.Get(t.Context(), keyRead{key: "k"})
	require.NoError(t, err)
	require.Equal(t, "v2", v)
}

// slowRead is a read still being made when the reader's first session goes live.
type slowRead struct {
	key string
	w   *Watcher[*node]
}

func (r slowRead) From(ctx context.Context, n *node, b Bind) (string, bool, error) {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for r.w.Live() == 0 {
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-tick.C:
		}
	}
	return n.get(ctx, r.key, b)
}

// An answer read unwatched while a session went live is one the session passed by:
// the reader is told, to read it again, watched.
func TestAReaderIsToldASessionWentLiveWhileItRead(t *testing.T) {
	f, w, _ := cached(t, 1, watchedOnly)
	f.nodes[0].set("k", "v")
	c := traced[slowRead](f.tr, w, watchedOnly)
	changes := make(told, 1)
	c.Tell(changes)

	v, err := c.Get(t.Context(), slowRead{key: "k", w: w})
	require.NoError(t, err)
	require.Equal(t, "v", v)
	select {
	case <-changes:
	case <-time.After(10 * time.Second):
		t.Fatal("the reader was not told its answer went unwatched past a session")
	}
}

// forgetfulRead is a slowRead its reader forgets as it lands.
type forgetfulRead struct {
	key string
	w   *Watcher[*node]
	of  forgets
}

// forgets is a reader forgetting a read.
type forgets interface{ Forget(forgetfulRead) }

func (r forgetfulRead) From(ctx context.Context, n *node, b Bind) (string, bool, error) {
	v, bound, err := slowRead{key: r.key, w: r.w}.From(ctx, n, b)
	r.of.Forget(r)
	return v, bound, err
}

func (r forgetfulRead) traceKey() string { return r.key }

// A READER THAT FORGETS WHAT A SESSION PASSED BY as it lands is told all the same: its
// Get still hands the answer on, read unwatched.
func TestAReaderForgettingWhatASessionPassedIsStillTold(t *testing.T) {
	f, w, _ := cached(t, 1, watchedOnly)
	f.nodes[0].set("k", "v")
	c := traced[forgetfulRead](f.tr, w, watchedOnly)
	changes := make(told, 1)
	c.Tell(changes)

	v, err := c.Get(t.Context(), forgetfulRead{key: "k", w: w, of: c})
	require.NoError(t, err)
	require.Equal(t, "v", v)
	select {
	case <-changes:
	case <-time.After(10 * time.Second):
		t.Fatal("the reader was not told its answer went unwatched past a session")
	}
}

// The reads spread over two sessions only while both are live, and a session ends
// after Misses beats unheard: three, at fastLimits' beat, is a stall a starved box
// reaches. Here a session ends only when its node goes, which is what the test drives.
func TestTwoNodesKeepAReaderWhenOneGoes(t *testing.T) {
	wl := fastWatcher
	wl.Misses = 1 << 20
	f, w, c := cachedWith(t, 2, watchedOnly, wl)
	live(t, w, 2)

	keys := []string{"a", "b", "c", "d"}
	for _, k := range keys {
		_, err := c.Get(t.Context(), keyRead{key: k})
		require.ErrorIs(t, err, errAbsent)
	}
	on := map[libp2ppeer.ID]int{}
	for _, k := range keys {
		a, ok := held(c, k)
		require.True(t, ok)
		on[a.s.peer]++
	}
	require.Len(t, on, 2, "the reads are spread over both nodes")

	// Written on both, as a replicated database would: each node tells what it bound.
	for _, s := range f.nodes {
		for _, k := range keys {
			s.set(k, "v")
		}
	}
	require.Eventually(t, func() bool {
		for _, k := range keys {
			if v, err := c.Get(t.Context(), keyRead{key: k}); err != nil || v != "v" {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "every key was written, whichever node watched it")

	// One node goes: its answers go with it, and the reader reads on through the other.
	gone := f.nodes[0]
	f.drop(gone)
	gone.srv.Close()
	live(t, w, 1)
	for _, k := range keys {
		if a, ok := held(c, k); ok {
			require.NotEqual(t, gone.id, a.s.peer, "nothing is cached through a node that went")
		}
		v, err := c.Get(t.Context(), keyRead{key: k})
		require.NoError(t, err)
		require.Equal(t, "v", v)
	}
}

func TestAnEvictedAnswerIsReleasedWhereItWasBound(t *testing.T) {
	limits := watchedOnly
	limits.Max = 1
	f, w, c := cached(t, 1, limits)
	live(t, w, 1)
	for _, k := range []string{"a", "b"} {
		_, err := c.Get(t.Context(), keyRead{key: k})
		require.ErrorIs(t, err, errAbsent)
	}
	require.Equal(t, 1, c.Len(), "past its bound the oldest is let go")
	srv := f.nodes[0].srv
	require.Eventually(t, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		total := 0
		for _, s := range srv.sessions {
			total += len(s.entries)
		}
		return total == 1
	}, 10*time.Second, 10*time.Millisecond, "and released where it was bound")

	c.Forget(keyRead{key: "b"})
	require.Zero(t, c.Len(), "a forgotten answer is let go")
	c.Forget(keyRead{key: "never-read"})
}

// MAX IS HOW MANY ANSWERS ARE HELD: one forgotten, or told changed, makes room, and
// the oldest still held is let go only once more than Max are.
func TestMaxCountsOnlyTheAnswersHeld(t *testing.T) {
	limits := watchedOnly
	limits.Max = 2
	f, w, c := cached(t, 1, limits)
	live(t, w, 1)
	get := func(key string) {
		t.Helper()
		_, err := c.Get(t.Context(), keyRead{key: key})
		require.ErrorIs(t, err, errAbsent)
	}
	holds := func(keys ...string) {
		t.Helper()
		for _, k := range keys {
			_, ok := held(c, k)
			require.True(t, ok, "%s was let go", k)
		}
		require.Equal(t, len(keys), c.Len())
	}

	get("y")
	get("x")
	c.Forget(keyRead{key: "x"})
	get("z")
	get("y")
	require.Equal(t, 1, asked(f.tr, "y"), "y was let go with one other answer held, and asked again")
	holds("y", "z")

	f.nodes[0].set("z", "v")
	require.Eventually(t, func() bool {
		_, ok := held(c, "z")
		return !ok
	}, 10*time.Second, 10*time.Millisecond, "z was never told changed")
	get("u")
	holds("y", "u")

	get("v")
	holds("u", "v")
}

// Answers let go before Max is reached do not pile up in what Max counts.
func TestAnswersLetGoDoNotPileUp(t *testing.T) {
	_, w, c := cached(t, 1, watchedOnly)
	live(t, w, 1)
	for range 200 {
		_, err := c.Get(t.Context(), keyRead{key: "k"})
		require.ErrorIs(t, err, errAbsent)
		c.Forget(keyRead{key: "k"})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Zero(t, c.held)
	require.LessOrEqual(t, len(c.order), 2*1+64, "every answer let go is still in order")
}

// AN ANSWER READ ON A LIVE SESSION THAT ITS NODE WOULD NOT BIND is watched by nobody,
// so it is not cached: the next Get asks again. Only an answer read with no session
// is cached unwatched.
func TestAnAnswerItsSessionDidNotBindIsNotCached(t *testing.T) {
	one := fastLimits
	one.Entries = 1
	f := &fleet{nodes: []*service{newService(t, one)}, tr: newTrace(wallClock{})}
	w := NewWatcher[*node](f, fastWatcher)
	t.Cleanup(w.Close)
	c := traced[keyRead](f.tr, w, watchedOnly)
	t.Cleanup(func() { holdsToContract(t, f.tr) })
	live(t, w, 1)

	_, err := c.Get(t.Context(), keyRead{key: "a"})
	require.ErrorIs(t, err, errAbsent)
	a, ok := held(c, "a")
	require.True(t, ok)
	require.NotNil(t, a.s, "the first fills the session")

	_, err = c.Get(t.Context(), keyRead{key: "b"})
	require.ErrorIs(t, err, errAbsent)
	f.nodes[0].set("b", "v")
	v, err := c.Get(t.Context(), keyRead{key: "b"})
	require.NoError(t, err, "an answer the session's node would not bind was handed out again")
	require.Equal(t, "v", v)
	require.Equal(t, 2, asked(f.tr, "b"))
	_, ok = held(c, "b")
	require.False(t, ok, "an answer the session's node would not bind was cached")
}

// A GET THAT WAITED ON A READ ITS SESSION WOULD NOT BIND reads for itself: what the
// cache never kept, it hands on to no Get but the one that read it.
func TestAGetThatWaitedOnAnAnswerItsSessionDidNotBindReadsItself(t *testing.T) {
	one := fastLimits
	one.Entries = 1
	f := &fleet{nodes: []*service{newService(t, one)}, tr: newTrace(wallClock{})}
	w := NewWatcher[*node](f, fastWatcher)
	t.Cleanup(w.Close)
	t.Cleanup(func() { holdsToContract(t, f.tr) })
	live(t, w, 1)
	c := traced[gatedRead](f.tr, w, watchedOnly)
	open := make(chan struct{})
	close(open)
	_, err := c.Get(t.Context(), gatedRead{key: "a", tr: f.tr, asked: make(chan Bind, 1), gate: open})
	require.ErrorIs(t, err, errAbsent, "the first fills the session")

	f.nodes[0].set("b", "v")
	r := gatedRead{key: "b", tr: f.tr, asked: make(chan Bind, 2), gate: make(chan struct{})}
	done := make(chan error, 2)
	get := func() {
		v, err := c.Get(t.Context(), r)
		if err == nil && v != "v" {
			err = errors.New("read " + v)
		}
		done <- err
	}
	go get()
	<-r.asked
	go get()
	require.Eventually(t, func() bool { return seen(f.tr, calling, "b") == 2 }, 10*time.Second, time.Millisecond)
	close(r.gate)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.Equal(t, 2, asked(f.tr, "b"), "a Get handed on an answer the session's node would not bind")
}

// AN ANSWER LET GO WHILE ITS SESSION IS DYING is told of as the session dies: dying,
// the session tells the reader of everything it held, and an answer released there
// first would be left out.
func TestAnAnswerLetGoAsItsSessionDiesIsToldOf(t *testing.T) {
	f, w, c := cached(t, 1, watchedOnly)
	live(t, w, 1)
	f.nodes[0].set("k", "v")
	_, err := c.Get(t.Context(), keyRead{key: "k"})
	require.NoError(t, err)
	a, ok := held(c, "k")
	require.True(t, ok)
	require.NotNil(t, a.s)

	// The moment within die after the session is marked dead and before it lets go
	// of what it holds, when a Get finding the session dead lets the answer go.
	a.s.dead.Store(true)
	c.drop(a)
	before := seen(f.tr, notified, "")
	a.s.die()
	require.Greater(t, seen(f.tr, notified, ""), before, "the reader was not told the session holding its answer died")
}

// asked is how many times key was asked of a node.
func asked(tr *trace, key string) int { return seen(tr, asking, key) }

// seen is how many events of a kind tr holds for key.
func seen(tr *trace, of kind, key string) int {
	events, _ := tr.snapshot()
	n := 0
	for _, e := range events {
		if e.kind == of && e.read == key {
			n++
		}
	}
	return n
}

func TestWithNoSessionAnAnswerLastsItsBudget(t *testing.T) {
	at := &handClock{at: time.Unix(1_700_000_000, 0)}
	f := &fleet{nodes: []*service{newService(t, fastLimits)}, tr: newTrace(at)}
	limits := fastWatcher
	limits.Sessions = 0
	w := NewWatcher[*node](f, limits)
	t.Cleanup(w.Close)
	c := traced[keyRead](f.tr, w, CacheLimits{Max: 8, Watched: time.Hour, Unwatched: time.Minute})
	t.Cleanup(func() { holdsToContract(t, f.tr) })

	_, err := c.Get(t.Context(), keyRead{key: "shop"})
	require.ErrorIs(t, err, errAbsent)
	a, ok := held(c, "shop")
	require.True(t, ok)
	require.Nil(t, a.s, "cached unwatched")

	f.nodes[0].set("shop", "v")
	_, err = c.Get(t.Context(), keyRead{key: "shop"})
	require.ErrorIs(t, err, errAbsent, "inside the budget it is what was cached")

	at.advance(2 * time.Minute)
	v, err := c.Get(t.Context(), keyRead{key: "shop"})
	require.NoError(t, err, "past it the node is asked again")
	require.Equal(t, "v", v)
}

func TestAReadThatCouldNotLookCachesNothing(t *testing.T) {
	f, w, c := cached(t, 1, watchedOnly)
	live(t, w, 1)
	f.nodes[0].mu.Lock()
	f.nodes[0].down = true
	f.nodes[0].mu.Unlock()
	_, err := c.Get(t.Context(), keyRead{key: "shop"})
	require.ErrorIs(t, err, errDown)
	require.Zero(t, c.Len())

	// Nor through the node any node is when no session is live.
	alone := &fleet{nodes: f.nodes, tr: newTrace(wallClock{})}
	none := NewWatcher[*node](alone, WatcherLimits{Retry: time.Hour, Misses: 3, Forget: time.Hour, Open: time.Second})
	t.Cleanup(none.Close)
	unwatched := traced[keyRead](alone.tr, none, watchedOnly)
	t.Cleanup(func() { holdsToContract(t, alone.tr) })
	_, err = unwatched.Get(t.Context(), keyRead{key: "shop"})
	require.ErrorIs(t, err, errDown)
	require.Zero(t, unwatched.Len())
}

// silent is a session's stream that says nothing until it is cancelled.
type silent struct{ ctx context.Context }

func (s silent) Receive() bool                  { <-s.ctx.Done(); return false }
func (silent) Msg() *protocolcachev1.WatchEvent { return nil }
func (s silent) Err() error                     { return s.ctx.Err() }

// tellOnce is a cached answer that closes its channel when called.
type tellOnce chan struct{}

func (t tellOnce) changed() { close(t) }

func TestASessionThatStopsBeatingIsEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	told := make(chan struct{})
	n := &node{closed: make(chan struct{})}
	s := &watchSession[*node]{node: n, beat: 10 * time.Millisecond, stream: silent{ctx}, cancel: cancel,
		entries: map[uint64]subscriber{1: tellOnce(told)}}

	done := make(chan struct{})
	go func() { s.follow(2); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a silent session was never ended")
	}
	require.True(t, s.dead.Load())
	select {
	case <-told:
	default:
		t.Fatal("what it cached was not let go")
	}
	select {
	case <-n.closed:
	default:
		t.Fatal("its node was not closed")
	}
	require.False(t, s.hold(2, tellOnce(make(chan struct{}))), "a dead session holds nothing new")
}

func TestAReaderWithNoNodeAnywhereIsRefused(t *testing.T) {
	w := NewWatcher[*node](&fleet{}, fastWatcher)
	t.Cleanup(w.Close)
	c := NewCache[*node, keyRead, string](w, watchedOnly, absences{})
	_, err := c.Get(t.Context(), keyRead{key: "shop"})
	require.ErrorContains(t, err, "no node runs the service")

	// Found, but not one could be reached.
	unreachable := &fleet{}
	s := newService(t, fastLimits)
	unreachable.nodes = []*service{s}
	dials := &refusing{fleet: unreachable}
	w2 := NewWatcher[*node](dials, WatcherLimits{Retry: time.Hour, Misses: 3, Forget: time.Hour, Open: time.Second})
	t.Cleanup(w2.Close)
	_, err = NewCache[*node, keyRead, string](w2, watchedOnly, absences{}).Get(t.Context(), keyRead{key: "shop"})
	require.ErrorIs(t, err, ErrUnreached)
}

// refusing finds its fleet's nodes and reaches none of them.
type refusing struct{ *fleet }

func (refusing) Dial(libp2ppeer.ID) (*node, error) { return nil, errors.New("refused") }

func TestAnAnswerCachedBeforeAnySessionIsReadAgainOnceOneIsLive(t *testing.T) {
	f, w, c := cached(t, 1, watchedOnly)
	changes := make(told, 1)
	c.Tell(changes)

	// The first read opens the watcher and does not wait for it.
	_, err := c.Get(t.Context(), keyRead{key: "early"})
	require.ErrorIs(t, err, errAbsent)
	live(t, w, 1)
	select {
	case <-changes:
	case <-time.After(10 * time.Second):
		t.Fatal("a reader holding an answer nobody watched was not told a session went live")
	}

	f.nodes[0].set("early", "v")
	require.Eventually(t, func() bool {
		v, err := c.Get(t.Context(), keyRead{key: "early"})
		return err == nil && v == "v"
	}, 5*time.Second, 10*time.Millisecond, "an answer cached unwatched for an hour is read again, and watched, once a session is live")
}

func TestReadersOfOneAnswerAtOnceShareIt(t *testing.T) {
	f, w, c := cached(t, 1, watchedOnly)
	live(t, w, 1)
	f.nodes[0].set("shared", "v")
	results := make(chan error, 8)
	for range 8 {
		go func() {
			v, err := c.Get(t.Context(), keyRead{key: "shared"})
			if err == nil && v != "v" {
				err = errors.New("another answer")
			}
			results <- err
		}()
	}
	for range 8 {
		require.NoError(t, <-results)
	}
	require.Equal(t, 1, c.Len())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a, ok := held(c, "shared")
	require.True(t, ok)
	require.NoError(t, a.wait(ctx), "a ready answer waits on nothing")
	waiting := &answer[*node, keyRead, string]{done: make(chan struct{})}
	require.ErrorIs(t, waiting.wait(ctx), context.Canceled, "one still being read waits on its caller's context")
}

// What a cache holds is the reads it has a value for: not an absence, and not one
// gone stale.
func TestHeldIsTheReadsWithAValue(t *testing.T) {
	f, w, c := cached(t, 1, watchedOnly)
	live(t, w, 1)
	f.nodes[0].set("there", "v")
	_, err := c.Get(t.Context(), keyRead{key: "there"})
	require.NoError(t, err)
	_, err = c.Get(t.Context(), keyRead{key: "absent"})
	require.ErrorIs(t, err, errAbsent)
	require.Equal(t, []keyRead{{key: "there"}}, c.Held())

	a, ok := held(c, "there")
	require.True(t, ok)
	a.stale.Store(true)
	require.Empty(t, c.Held(), "a stale answer is held")
}

// What a cache watches is the answers a live session holds: not one cached
// unwatched, not a failure to look, not one gone stale, and not one whose session
// ended.
func TestWatchedIsWhatALiveSessionHolds(t *testing.T) {
	_, _, c := cached(t, 1, watchedOnly)
	s := &watchSession[*node]{}
	put := func(key string, a *answer[*node, keyRead, string]) *answer[*node, keyRead, string] {
		a.r = keyRead{key: key}
		a.ready.Store(true)
		c.cached.Store(a.r, a)
		return a
	}
	put("watched", &answer[*node, keyRead, string]{ok: true, s: s})
	put("unwatched", &answer[*node, keyRead, string]{ok: true})
	put("failed", &answer[*node, keyRead, string]{s: s, err: errors.New("unreachable")})
	put("stale", &answer[*node, keyRead, string]{ok: true, s: s}).stale.Store(true)
	require.Equal(t, 1, c.Watched())
	s.dead.Store(true)
	require.Zero(t, c.Watched(), "an answer whose session ended is watched")
}
