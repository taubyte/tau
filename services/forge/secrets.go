package forge

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect"
)

// secrets.go caches hook lookups, bounded because the key is a stranger's string;
// ratelimit.go bounds what reaches it. Only a usable hook is remembered: a miss or
// a failed lookup is not, so a newly set secret works at once everywhere. A
// remembered hook that fails to verify a delivery is asked again once
// (webhook.go), which is what makes rotation correct on every forge node.

// cache is a bounded, expiring map. Entries leave by expiry or, when the map is
// full, oldest-inserted-first.
type cache[V any] struct {
	max   int
	ttl   time.Duration
	clock clock

	mu    sync.Mutex
	items map[string]cacheEntry[V]
	order []string
}

type cacheEntry[V any] struct {
	value V
	at    time.Time
}

func newCache[V any](max int, ttl time.Duration, clock clock) *cache[V] {
	return &cache[V]{
		max:   max,
		ttl:   ttl,
		clock: clock,
		items: make(map[string]cacheEntry[V], min(max, 64)),
	}
}

func (c *cache[V]) loadLocked(key string) (cacheEntry[V], bool) {
	entry, ok := c.items[key]
	if !ok {
		return cacheEntry[V]{}, false
	}
	if c.clock.Now().Sub(entry.at) >= c.ttl {
		c.deleteLocked(key)
		return cacheEntry[V]{}, false
	}
	return entry, true
}

func (c *cache[V]) storeLocked(key string, value V) {
	if _, ok := c.items[key]; !ok {
		c.order = append(c.order, key)
	}
	c.items[key] = cacheEntry[V]{value: value, at: c.clock.Now()}

	// Oldest-inserted-first, not LRU: the ceiling and the global rate limit are what
	// hold.
	for len(c.order) > c.max {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.items, oldest)
	}
}

func (c *cache[V]) deleteLocked(key string) {
	delete(c.items, key)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

// hookCache is the webhook route's cache: one lookup in flight per project, and
// tickets so only the latest lookup for a project may write it; a slow
// pre-rotation answer cannot restore an old secret. The mutex is never held
// across a lookup.
type hookCache struct {
	*cache[hookEntry]
	hooks   Hooks
	timeout time.Duration

	seq     uint64
	flights map[string]*hookFlight
}

type hookEntry struct {
	hook   Hook
	ticket uint64
}

type hookFlight struct {
	ticket uint64
	done   chan struct{}
	hook   Hook
	err    error
}

// hookLookup is one answer and where it came from. cached is what the webhook
// route needs to know: only a remembered hook can be stale.
type hookLookup struct {
	hook   Hook
	cached bool
	ticket uint64
}

func newHookCache(cfg Config, clock clock, hooks Hooks) *hookCache {
	return &hookCache{
		cache:   newCache[hookEntry](cfg.SecretCacheMax, cfg.SecretCacheTTL, clock),
		hooks:   hooks,
		timeout: cfg.CallTimeout,
		flights: make(map[string]*hookFlight),
	}
}

// get answers from the cache, joins the lookup for project, or starts one; cache
// and flights are read under one lock.
func (c *hookCache) get(ctx context.Context, project string) (hookLookup, error) {
	return c.await(ctx, project, 0)
}

// refresh asks again for a hook answered with ticket, joining only a lookup
// started after that answer.
func (c *hookCache) refresh(ctx context.Context, project string, ticket uint64) (hookLookup, error) {
	return c.await(ctx, project, ticket+1)
}

func (c *hookCache) await(ctx context.Context, project string, notBefore uint64) (hookLookup, error) {
	c.mu.Lock()
	if notBefore == 0 {
		if entry, ok := c.loadLocked(project); ok {
			c.mu.Unlock()
			return hookLookup{hook: entry.value.hook, cached: true, ticket: entry.value.ticket}, nil
		}
	}
	f, ok := c.flights[project]
	if !ok || f.ticket < notBefore {
		c.seq++
		f = &hookFlight{ticket: c.seq, done: make(chan struct{})}
		c.flights[project] = f
		go c.run(ctx, project, f)
	}
	c.mu.Unlock()

	select {
	case <-f.done:
		return hookLookup{hook: f.hook, ticket: f.ticket}, f.err
	case <-ctx.Done():
		return hookLookup{}, ctx.Err()
	}
}

// run is one lookup, its context outliving the starting request since others may
// wait on it, bounded by the call timeout.
func (c *hookCache) run(ctx context.Context, project string, f *hookFlight) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.timeout)
	f.hook, f.err = c.hooks.Hook(ctx, project)
	cancel()

	c.mu.Lock()
	if c.flights[project] == f {
		delete(c.flights, project)
		switch {
		case f.err == nil && f.hook.signed():
			c.storeLocked(project, hookEntry{hook: f.hook, ticket: f.ticket})
		case absent(f.err) || f.err == nil:
			// An authoritative absence, or a hook with no secret, evicts. A failure to ask
			// leaves the entry and its expiry as they were.
			c.deleteLocked(project)
		}
	}
	c.mu.Unlock()
	close(f.done)
}

// drop discards what is held for project and detaches any lookup in flight, so
// that lookup's answer, which may predate whatever made the caller drop, is not
// remembered.
func (c *hookCache) drop(project string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteLocked(project)
	delete(c.flights, project)
}

// absent reports whether an error is the cloud's ANSWER that there is no hook,
// rather than a failure to get an answer. The first is a denial; the second is a
// 503, because this node cannot say either way.
func absent(err error) bool {
	if errors.Is(err, ErrNoHook) {
		return true
	}
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodePermissionDenied:
		return true
	default:
		return false
	}
}
