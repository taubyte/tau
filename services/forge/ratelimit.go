package forge

import (
	"sync"
	"time"
)

// Two limits on the webhook route: a per-hook limit for fairness (keyed by a
// stranger's string, so bounded and evictable, hence not the bound that holds)
// and a global one, unkeyable, that is the bound that holds. A request is admitted
// before anything is proven because the proof itself costs a hook lookup. Limits
// are per process.

// bucket is a token bucket that refills continuously.
type bucket struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time

	burst  float64
	perSec float64
	clock  clock
}

// newBucket returns a full bucket, or nil when the rate is "no limit".
func newBucket(r Rate, clock clock) *bucket {
	if r.Burst <= 0 || r.Per <= 0 {
		return nil
	}
	return &bucket{
		tokens: float64(r.Burst),
		last:   clock.Now(),
		burst:  float64(r.Burst),
		perSec: float64(r.Burst) / r.Per.Seconds(),
		clock:  clock,
	}
}

// allow takes a token if there is one. A nil bucket is no limit.
func (b *bucket) allow() bool {
	if b == nil {
		return true
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.clock.Now()
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.last = now
		b.tokens = min(b.burst, b.tokens+elapsed.Seconds()*b.perSec)
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// buckets is one bucket per hook id, each kept one refill period: a bucket idle
// that long is full anyway.
type buckets struct {
	*cache[*bucket]
	rate Rate
}

func newBuckets(cfg Config, clock clock) *buckets {
	return &buckets{cache: newCache[*bucket](cfg.SecretCacheMax, max(cfg.HookRate.Per, time.Second), clock), rate: cfg.HookRate}
}

// allow takes a token from key's bucket, minting a full one if it has none.
func (b *buckets) allow(key string) bool {
	b.mu.Lock()
	entry, ok := b.loadLocked(key)
	if !ok {
		entry.value = newBucket(b.rate, b.clock)
		b.storeLocked(key, entry.value)
	}
	b.mu.Unlock()
	return entry.value.allow()
}
