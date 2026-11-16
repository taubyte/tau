package ingress

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// Two limits on the job API: a per-credential limit for fairness (keyed by a
// stranger's string, so bounded and evictable, hence not the bound that holds)
// and a global one, unkeyable, that is the bound that holds. Requests are admitted
// before anything is proven because the proof itself costs: a job read through a
// raft barrier. Limits are per process.

// bucket is a token bucket that refills continuously.
type bucket struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time

	burst   float64
	perSec  float64
	nowFunc func() time.Time
}

// newBucket returns a full bucket, or nil when the rate is "no limit".
func newBucket(r Rate, now func() time.Time) *bucket {
	if r.Burst <= 0 || r.Per <= 0 {
		return nil
	}
	return &bucket{
		tokens:  float64(r.Burst),
		last:    now(),
		burst:   float64(r.Burst),
		perSec:  float64(r.Burst) / r.Per.Seconds(),
		nowFunc: now,
	}
}

// allow takes a token if there is one. A nil bucket is no limit, so a Config
// that asked for none does not need a branch at every call site.
func (b *bucket) allow() bool {
	if b == nil {
		return true
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.nowFunc()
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

// allowCaller takes a token from one credential's bucket, keyed by its SHA-256 so
// no credential outlives the request in a map; a collision-resistant hash because
// the caller chooses the input.
func (s *Service) allowCaller(token string) bool {
	digest := sha256.Sum256([]byte(token))
	return keyed(s.callerBuckets, hex.EncodeToString(digest[:]), s.cfg.CallerRate, s.now)
}

// keyed finds a key's bucket in the bounded map, minting a full one if it has
// none, and takes a token from it. A bucket is kept one refill period: a bucket
// idle that long is full anyway.
func keyed(buckets *cache[*bucket], key string, rate Rate, now func() time.Time) bool {
	b, _ := buckets.do(key, func() (*bucket, error) {
		return newBucket(rate, now), nil
	})
	return b.allow()
}

// cache is a bounded, expiring map of one fetch's outcome. Entries leave by
// expiry or, when the map is full, oldest-inserted-first.
type cache[V any] struct {
	max int
	ttl time.Duration
	now func() time.Time

	mu    sync.Mutex
	items map[string]cacheEntry[V]
	order []string
}

type cacheEntry[V any] struct {
	value V
	at    time.Time
}

func newCache[V any](max int, ttl time.Duration, now func() time.Time) *cache[V] {
	return &cache[V]{
		max:   max,
		ttl:   ttl,
		now:   now,
		items: make(map[string]cacheEntry[V], min(max, 64)),
	}
}

// do returns the remembered value for key, or fetches and remembers it; a failed
// fetch is not remembered. The fetch runs without the lock, so a concurrent cold
// key may be fetched twice.
func (c *cache[V]) do(key string, fetch func() (V, error)) (V, error) {
	if entry, ok := c.load(key); ok {
		return entry.value, nil
	}

	value, err := fetch()
	if err == nil {
		c.store(key, cacheEntry[V]{value: value, at: c.now()})
	}
	return value, err
}

func (c *cache[V]) load(key string) (cacheEntry[V], bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loadLocked(key)
}

func (c *cache[V]) loadLocked(key string) (cacheEntry[V], bool) {
	entry, ok := c.items[key]
	if !ok {
		return cacheEntry[V]{}, false
	}
	if c.now().Sub(entry.at) >= c.ttl {
		delete(c.items, key)
		c.forget(key)
		return cacheEntry[V]{}, false
	}
	return entry, true
}

func (c *cache[V]) store(key string, entry cacheEntry[V]) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storeLocked(key, entry)
}

func (c *cache[V]) storeLocked(key string, entry cacheEntry[V]) {
	if _, ok := c.items[key]; !ok {
		c.order = append(c.order, key)
	}
	c.items[key] = entry

	// Oldest-inserted-first, not LRU: the ceiling and the global rate limit are what
	// hold.
	for len(c.order) > c.max {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.items, oldest)
	}
}

func (c *cache[V]) forget(key string) {
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}
