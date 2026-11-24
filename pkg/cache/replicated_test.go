package cache

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/cache/v1"
)

// stopped is a clock that moves only when told.
type stopped struct {
	mu sync.Mutex
	at time.Time
}

func (s *stopped) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at
}

func (s *stopped) add(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at = s.at.Add(d)
}

// wire is replicas in one process, each write handed straight to the others.
type wire struct {
	mu       sync.Mutex
	replicas map[string]*Replicated
	cut      map[string]bool
	fail     error
}

func newWire() *wire { return &wire{replicas: map[string]*Replicated{}, cut: map[string]bool{}} }

func (w *wire) others(self string) []*Replicated {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []*Replicated
	for id, r := range w.replicas {
		if id != self && !w.cut[id] && !w.cut[self] {
			out = append(out, r)
		}
	}
	return out
}

// end is one replica's Links on the wire.
type end struct {
	w    *wire
	self string
}

func (e end) Publish(_ context.Context, m *cachev1.Write) error {
	for _, r := range e.w.others(e.self) {
		r.Apply(m)
	}
	return nil
}

func (e end) Pull(_ context.Context, cache string) ([]*cachev1.Write, error) {
	if e.w.fail != nil {
		return nil, e.w.fail
	}
	var out []*cachev1.Write
	for _, r := range e.w.others(e.self) {
		out = append(out, r.Writes()...)
	}
	return out, nil
}

func (w *wire) replica(t *testing.T, self string, clock Clock) *Replicated {
	t.Helper()
	r, err := Replicate(t.Context(), Replica{Name: "keys", Self: self, Links: end{w, self}, Clock: clock, Resync: time.Hour})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })
	w.mu.Lock()
	w.replicas[self] = r
	w.mu.Unlock()
	return r
}

func held(t *testing.T, r *Replicated, key string) string {
	t.Helper()
	v, ok, err := r.Get(t.Context(), key)
	require.NoError(t, err)
	if !ok {
		return ""
	}
	return string(v)
}

func TestReplicasHoldTheNewerWrite(t *testing.T) {
	ctx := t.Context()
	w := newWire()
	ca, cb := &stopped{at: time.Unix(100, 0)}, &stopped{at: time.Unix(100, 0)}
	a, b := w.replica(t, "a", ca), w.replica(t, "b", cb)

	require.NoError(t, a.Put(ctx, "k", []byte("from a")))
	require.Equal(t, "from a", held(t, b, "k"))

	// Written apart, the later clock wins on both, whichever arrives last.
	w.cut["b"] = true
	cb.add(time.Second)
	require.NoError(t, b.Put(ctx, "k", []byte("from b, later")))
	require.NoError(t, a.Put(ctx, "k", []byte("from a, earlier")))
	w.cut["b"] = false
	require.NoError(t, a.Sync(ctx))
	require.NoError(t, b.Sync(ctx))
	require.Equal(t, "from b, later", held(t, a, "k"))
	require.Equal(t, "from b, later", held(t, b, "k"))

	// One stamp: the higher origin wins.
	a.Apply(&cachev1.Write{Cache: "keys", Key: "tie", Value: []byte("a"), Stamp: 7, Origin: "a"})
	a.Apply(&cachev1.Write{Cache: "keys", Key: "tie", Value: []byte("z"), Stamp: 7, Origin: "z"})
	a.Apply(&cachev1.Write{Cache: "keys", Key: "tie", Value: []byte("b"), Stamp: 7, Origin: "b"})
	require.Equal(t, "z", held(t, a, "tie"))

	// A node's own writes in one instant still order.
	require.NoError(t, a.Put(ctx, "same", []byte("1")))
	require.NoError(t, a.Put(ctx, "same", []byte("2")))
	require.Equal(t, "2", held(t, a, "same"))
	require.Equal(t, "2", held(t, b, "same"))

	// A write to another cache is not this one's, nor one with no key.
	a.Apply(&cachev1.Write{Cache: "other", Key: "x", Value: []byte("x"), Stamp: 1})
	a.Apply(&cachev1.Write{Cache: "keys", Value: []byte("x"), Stamp: 1})
	keys, err := a.List(ctx, "")
	require.NoError(t, err)
	require.Equal(t, []string{"k", "same", "tie"}, keys)
}

func TestALateReplicaHoldsWhatWasWrittenBeforeIt(t *testing.T) {
	ctx := t.Context()
	w := newWire()
	clock := &stopped{at: time.Unix(100, 0)}
	a := w.replica(t, "a", clock)
	require.NoError(t, a.Put(ctx, "keys/1", []byte("one")))
	require.NoError(t, a.Put(ctx, "keys/2", []byte("two")))
	require.NoError(t, a.Delete(ctx, "keys/2"))

	b := w.replica(t, "b", clock)
	require.Equal(t, "one", held(t, b, "keys/1"))
	keys, err := b.List(ctx, "keys/")
	require.NoError(t, err)
	require.Equal(t, []string{"keys/1"}, keys)
}

func TestADeleteIsAWrite(t *testing.T) {
	ctx := t.Context()
	w := newWire()
	clock := &stopped{at: time.Unix(100, 0)}
	a, b := w.replica(t, "a", clock), w.replica(t, "b", clock)
	require.NoError(t, a.Put(ctx, "k", []byte("v")))
	stale := a.Writes()[0]

	clock.add(time.Second)
	require.NoError(t, b.Delete(ctx, "k"))
	require.Empty(t, held(t, a, "k"))
	a.Apply(stale)
	require.Empty(t, held(t, a, "k"), "an older write brought a deleted entry back")

	// Remembered for a while, then forgotten.
	clock.add(forgetDeletes + time.Second)
	require.NoError(t, a.Sync(ctx))
	require.NoError(t, b.Sync(ctx))
	require.Empty(t, a.Writes())
	require.Empty(t, b.Writes())
}

func TestAReplicaThatMissedWritesHealsOnResync(t *testing.T) {
	w := newWire()
	clock := &stopped{at: time.Unix(100, 0)}
	a := w.replica(t, "a", clock)
	b, err := Replicate(t.Context(), Replica{Name: "keys", Self: "b", Links: end{w, "b"}, Clock: clock, Resync: 10 * time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(func() { b.Close() })
	w.mu.Lock()
	w.cut["b"] = true
	w.replicas["b"] = b
	w.mu.Unlock()

	require.NoError(t, a.Put(t.Context(), "k", []byte("v")))
	require.Empty(t, held(t, b, "k"))
	w.mu.Lock()
	w.cut["b"] = false
	w.mu.Unlock()
	require.Eventually(t, func() bool { return held(t, b, "k") == "v" }, 5*time.Second, 10*time.Millisecond)
}

func TestAReplicaRefuses(t *testing.T) {
	ctx := t.Context()
	w := newWire()
	clock := &stopped{at: time.Unix(100, 0)}
	for _, bad := range []Replica{
		{Self: "a", Links: end{w, "a"}, Clock: clock},
		{Name: "keys", Links: end{w, "a"}, Clock: clock},
		{Name: "keys", Self: "a", Clock: clock},
		{Name: "keys", Self: "a", Links: end{w, "a"}},
	} {
		_, err := Replicate(ctx, bad)
		require.Error(t, err)
	}

	w.fail = errors.New("nobody answers")
	_, err := Replicate(ctx, Replica{Name: "keys", Self: "a", Links: end{w, "a"}, Clock: clock})
	require.ErrorIs(t, err, w.fail)
	w.fail = nil

	a := w.replica(t, "a", clock)
	require.ErrorIs(t, a.Put(ctx, "", []byte("v")), ErrNoKey)
	_, ok, err := a.Get(ctx, "missing")
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, a.Close())
	require.NoError(t, a.Close())
	require.ErrorIs(t, a.Put(ctx, "k", []byte("v")), ErrClosed)
}

// A Cache over a replicated store keeps its lifetime and ceiling on each copy.
func TestACacheOverAReplicatedStore(t *testing.T) {
	ctx := t.Context()
	w := newWire()
	clock := &stopped{at: time.Unix(100, 0)}
	a, b := w.replica(t, "a", clock), w.replica(t, "b", clock)
	ca, err := Open(ctx, a, Config{Prefix: "c", TTL: time.Minute}, WithClock(clock.Now))
	require.NoError(t, err)
	require.NoError(t, ca.Put(ctx, "k", []byte("v")))
	cb, err := Open(ctx, b, Config{Prefix: "c", TTL: time.Minute}, WithClock(clock.Now))
	require.NoError(t, err)
	v, err := cb.Get(ctx, "k")
	require.NoError(t, err)
	require.Equal(t, "v", string(v))
}

// A cache over a copy counts what the other copies write: listed, held to the
// ceiling, forgotten when deleted, and spent once every entry has expired.
func TestACacheCountsWhatOtherCopiesWrite(t *testing.T) {
	ctx := t.Context()
	w := newWire()
	clock := &stopped{at: time.Unix(100, 0)}
	a, b := w.replica(t, "a", clock), w.replica(t, "b", clock)
	cfg := Config{Prefix: "c", TTL: time.Minute, Size: 64}
	ca, err := OpenReplicated(ctx, a, cfg, WithClock(clock.Now))
	require.NoError(t, err)
	cb, err := OpenReplicated(ctx, b, cfg, WithClock(clock.Now))
	require.NoError(t, err)
	require.True(t, cb.Spent(), "a cache holding nothing")

	require.NoError(t, ca.Put(ctx, "k", []byte("v")))
	keys, err := cb.List(ctx, "")
	require.NoError(t, err)
	require.Equal(t, []string{"k"}, keys, "a key another copy wrote")
	require.Equal(t, int64(2), cb.Used())
	require.False(t, cb.Spent())

	b.Apply(&cachev1.Write{Cache: "keys", Key: "elsewhere/k", Value: []byte("not ours"), Stamp: 1, Origin: "z"})
	require.Equal(t, int64(2), cb.Used(), "a key outside the cache's prefix")
	b.Apply(&cachev1.Write{Cache: "keys", Key: "c/short", Value: []byte("x"), Stamp: clock.Now().UnixNano(), Origin: "z"})
	require.Equal(t, int64(2), cb.Used(), "a value with no header is nothing the cache counts")

	require.NoError(t, ca.Delete(ctx, "k"))
	require.Zero(t, cb.Used(), "a key another copy deleted")

	require.NoError(t, ca.Put(ctx, "k", []byte("v")))
	clock.add(2 * time.Minute)
	require.True(t, cb.Spent(), "every entry expired")

	_, err = OpenReplicated(ctx, nil, cfg)
	require.ErrorIs(t, err, ErrNoStore)
}
