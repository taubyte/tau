// Package objectcache reads content-addressed objects through a pointer that moves,
// and keeps the objects.
//
// An object is named by its content, so once fetched it is correct forever and only
// memory bounds it. A pointer moves, so it is asked of the source every time: a
// source that keeps it (a protocolcache that holds it until the service says it
// moved) is what makes that cheap, and a second copy kept here on a clock would only
// serve old content for as long as the clock ran.
package objectcache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
)

// Key is what a pointer is resolved by, ordered so a listing of them is stable.
type Key[K any] interface {
	comparable
	Compare(K) int
}

// Pointer names the object it points at.
type Pointer[A comparable] interface {
	Address() A
}

// Source is where objects come from: what a key points at now, and the bytes at an
// address.
type Source[K any, A comparable, P any] interface {
	Resolve(ctx context.Context, at K) (P, error)
	Object(ctx context.Context, id A) ([]byte, error)
}

var (
	ErrNoParse  = errors.New("objectcache: a cache with no way to read an object cannot hold one")
	ErrNoSource = errors.New("objectcache: a cache with nothing to read from has nothing to answer")
)

// DefaultMax is how many objects are held. Old content addresses stay valid
// forever, so correctness is not a bound; this is.
const DefaultMax = 64

// Option configures a Cache.
type Option func(*options) error

type options struct {
	max int
}

// WithMax bounds how many objects are held.
func WithMax(n int) Option {
	return func(o *options) error {
		if n < 1 {
			return fmt.Errorf("objectcache: %d objects: a cache that holds nothing reloads on every request", n)
		}
		o.max = n
		return nil
	}
}

// Cache reads objects and keeps them.
type Cache[K Key[K], A comparable, P Pointer[A], T any] struct {
	source Source[K, A, P]

	// parse turns an object's bytes into whatever the caller keeps. It is the
	// only thing about this cache that is not generic: everything else is a
	// pointer with a deadline and a content address with a budget.
	parse func([]byte) (T, error)
	opts  options

	// A hit takes no lock: every request reads the table, and a mutex there held
	// every core to one. seen is every key asked for, the hint Keys gives. objects
	// is an address's *entry; mu serialises what changes it, a load claiming an
	// address and the eviction that may follow, and guards held.
	seen    sync.Map
	objects sync.Map
	mu      sync.Mutex
	held    int

	// used is the LRU's clock. An entry carries the stamp of its last use, unique, so
	// the least recently used is the smallest; a hit on the entry already most
	// recent writes nothing.
	used atomic.Uint64
}

// entry is one cached object. ready is closed when the load that claimed it
// finishes, so concurrent readers wait for one fetch: a deploy makes every in-flight
// request want the same object at once. loaded says so without the channel, whose
// receive takes its lock even once closed.
type entry[T any] struct {
	ready  chan struct{}
	loaded atomic.Bool
	value  T
	err    error
	used   atomic.Uint64
}

// New builds a cache over a source.
func New[K Key[K], A comparable, P Pointer[A], T any](source Source[K, A, P], parse func([]byte) (T, error), opts ...Option) (*Cache[K, A, P, T], error) {
	if source == nil {
		return nil, ErrNoSource
	}
	if parse == nil {
		return nil, ErrNoParse
	}

	o := options{max: DefaultMax}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, err
		}
	}

	return &Cache[K, A, P, T]{source: source, parse: parse, opts: o}, nil
}

// At is what a key currently points at, read.
func (c *Cache[K, A, P, T]) At(ctx context.Context, at K) (T, P, error) {
	var (
		zero  T
		blank P
	)
	pointer, err := c.pointer(ctx, at)
	if err != nil {
		return zero, blank, err
	}
	v, err := c.object(ctx, pointer.Address())
	if err != nil {
		return zero, blank, err
	}
	return v, pointer, nil
}

// Held is how many objects are cached.
func (c *Cache[K, A, P, T]) Held() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held
}

func (c *Cache[K, A, P, T]) pointer(ctx context.Context, at K) (P, error) {
	p, err := c.source.Resolve(ctx, at)
	if err != nil {
		return p, err
	}
	if _, ok := c.seen.Load(at); !ok {
		c.seen.Store(at, struct{}{})
	}
	return p, nil
}

func (c *Cache[K, A, P, T]) object(ctx context.Context, id A) (T, error) {
	if held, ok := c.objects.Load(id); ok {
		return c.read(held.(*entry[T]))
	}

	c.mu.Lock()
	if held, ok := c.objects.Load(id); ok {
		c.mu.Unlock()
		return c.read(held.(*entry[T]))
	}
	e := &entry[T]{ready: make(chan struct{})}
	c.touch(e)
	c.objects.Store(id, e)
	c.held++
	c.evict()
	c.mu.Unlock()

	raw, err := c.source.Object(ctx, id)
	if err == nil {
		e.value, err = c.parse(raw)
	}
	e.err = err
	e.loaded.Store(true)
	close(e.ready)

	// A failed load is not cached: it is usually the source being unreachable, and
	// remembering it would make the object never load again.
	if err != nil {
		c.mu.Lock()
		if held, ok := c.objects.Load(id); ok && held == e {
			c.objects.Delete(id)
			c.held--
		}
		c.mu.Unlock()
		var zero T
		return zero, err
	}
	return e.value, nil
}

// read waits for an entry another caller is loading, and counts the use.
func (c *Cache[K, A, P, T]) read(e *entry[T]) (T, error) {
	c.touch(e)
	if !e.loaded.Load() {
		<-e.ready
	}
	return e.value, e.err
}

func (c *Cache[K, A, P, T]) touch(e *entry[T]) {
	if latest := c.used.Load(); latest == 0 || e.used.Load() != latest {
		e.used.Store(c.used.Add(1))
	}
}

// evict drops the least recently used until the budget holds. It is called with c.mu
// held, on a load, so its scan of the at most max+1 entries is a load's cost.
func (c *Cache[K, A, P, T]) evict() {
	for c.held > c.opts.max {
		var oldest any
		least := uint64(0)
		c.objects.Range(func(id, held any) bool {
			if used := held.(*entry[T]).used.Load(); oldest == nil || used < least {
				oldest, least = id, used
			}
			return true
		})
		c.objects.Delete(oldest)
		c.held--
	}
}

// Keys is every key this cache has been asked for, in order. A router may send
// traffic where it is already warm; it is a hint, never a rule, or an object nobody
// has loaded would have nowhere to go.
func (c *Cache[K, A, P, T]) Keys() []K {
	var out []K
	c.seen.Range(func(at, _ any) bool {
		out = append(out, at.(K))
		return true
	})
	slices.SortFunc(out, func(a, b K) int { return a.Compare(b) })
	return out
}
