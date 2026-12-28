package protocolcache

import (
	"context"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// seedFor is the seed a randomised test runs from: PROTOCOLCACHE_SEED when set, so a
// failure can be run again, else a new one. Either is logged.
func seedFor(t *testing.T) uint64 {
	t.Helper()
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("PROTOCOLCACHE_SEED"); s != "" {
		parsed, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatalf("PROTOCOLCACHE_SEED=%q: %v", s, err)
		}
		seed = parsed
	}
	t.Logf("seed %d: run again with PROTOCOLCACHE_SEED=%d", seed, seed)
	return seed
}

// schedule is one randomised run: its nodes, the reader's cache, and how it moves.
type schedule struct {
	ctx    context.Context
	f      *fleet
	c      *tracedCache[keyRead]
	clock  *handClock
	keys   []string
	values atomic.Int64
}

// op is one step a reader or the service takes.
func (s *schedule) op(r *rand.Rand) {
	key := keyRead{key: s.keys[r.IntN(len(s.keys))]}
	switch n := r.IntN(100); {
	case n < 55:
		s.c.Get(s.ctx, key)
	case n < 75:
		// Written on every node, as a replicated database would, in any order.
		v := "v" + strconv.FormatInt(s.values.Add(1), 10)
		for _, i := range r.Perm(len(s.f.nodes)) {
			s.f.nodes[i].set(key.key, v)
		}
	case n < 82:
		s.c.Forget(key)
	case n < 90:
		s.clock.advance(time.Duration(r.IntN(90)) * time.Second)
	case n < 92:
		s.clock.advance(2 * time.Hour)
	case n < 96:
		// Every session on one node dropped, as a change that could not be queued does.
		s.f.nodes[r.IntN(len(s.f.nodes))].srv.Reset()
	default:
		srv := s.f.nodes[r.IntN(len(s.f.nodes))]
		srv.mu.Lock()
		srv.down = !srv.down
		srv.mu.Unlock()
	}
	if r.IntN(4) == 0 {
		time.Sleep(time.Duration(r.IntN(3000)) * time.Microsecond)
	}
}

func TestTheCacheKeepsItsContractUnderARandomSchedule(t *testing.T) {
	holdsToContract(t, scheduled(t, seedFor(t)))
}

// scheduled is the trace of one randomised run from seed: one to three nodes, one or
// two sessions, a Max that evicts or not, and four goroutines reading, writing,
// forgetting, moving the clock, dropping sessions and taking nodes down.
func scheduled(t testing.TB, seed uint64) *trace {
	r := rand.New(rand.NewPCG(seed, 0))
	clock := &handClock{at: time.Unix(1_700_000_000, 0)}
	f := &fleet{tr: newTrace(clock)}
	for range 1 + r.IntN(3) {
		f.nodes = append(f.nodes, newService(t, fastLimits))
	}
	wl := fastWatcher
	wl.Sessions = 1 + r.IntN(2)
	wl.Retry = 10 * time.Millisecond
	w := NewWatcher[*node](f, wl)
	t.Cleanup(w.Close)
	limits := CacheLimits{Max: 1 << 10, Watched: time.Hour, Unwatched: time.Minute}
	if r.IntN(2) == 0 {
		limits.Max = 2 + r.IntN(3)
	}
	s := &schedule{ctx: t.Context(), f: f, c: traced[keyRead](f.tr, w, limits), clock: clock, keys: []string{"a", "b", "c", "d", "e"}}

	var wg sync.WaitGroup
	for i := range 4 {
		wr := rand.New(rand.NewPCG(seed, uint64(i)+1))
		wg.Go(func() {
			for range 150 {
				s.op(wr)
			}
		})
	}
	wg.Wait()
	// Let what the last steps set going come back before the trace is read.
	time.Sleep(100 * time.Millisecond)
	return f.tr
}

func BenchmarkCheckingATrace(b *testing.B) {
	tr := scheduled(b, 1)
	events, limits := tr.snapshot()
	b.ReportMetric(float64(len(events)), "events")
	b.ReportAllocs()
	for b.Loop() {
		if found := breaches(events, limits); len(found) > 0 {
			b.Fatalf("seed 1 broke the contract: %s", found[0].what)
		}
	}
}
