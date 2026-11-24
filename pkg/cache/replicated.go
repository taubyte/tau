package cache

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	cachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/cache/v1"
)

// Replicated is a Store every node that opens it keeps in memory and never on
// disk (D39), its copies replicated over pubsub (D105): a write is published to
// every copy, and each copy keeps, per key, the write with the higher (stamp,
// origin), the newer winning. Every node that has heard the same writes holds
// the same entries, whatever order they arrived in.
//
// A DELETE IS A WRITE, its entry marked deleted, so a delete racing a write
// resolves the same way everywhere (AGENTS.md, kvdb rule 5). A delete is
// remembered for forgetDeletes, then dropped: a copy that missed it for longer,
// both its message and every resync, could bring the entry back. A cache is not a
// system of record, so that bound is the trade for not keeping deletes forever.
//
// A COPY THAT MISSED MESSAGES heals by pulling what the others hold: once when it
// opens, so a node that starts late has what was written before it, and then every
// resync interval.
//
// The newer write is the one whose writer's clock read later, so a writer with a
// fast clock wins a race it lost. A stamp is never less than one more than the
// key's stamp the writer held, so a node's own writes to a key always order.
type Replicated struct {
	name  string
	self  string
	links Links
	clock Clock

	mu      sync.RWMutex
	entries map[string]record
	heard   Heard

	stop chan struct{}
	done chan struct{}
}

// record is one key's newest write as a copy holds it.
type record struct {
	value   []byte
	stamp   int64
	origin  string
	deleted bool
}

func recordOf(w *cachev1.Write) record {
	return record{value: slices.Clone(w.GetValue()), stamp: w.GetStamp(), origin: w.GetOrigin(), deleted: w.GetDeleted()}
}

func (r record) write(cache, key string) *cachev1.Write {
	return &cachev1.Write{Cache: cache, Key: key, Value: slices.Clone(r.value), Stamp: r.stamp, Origin: r.origin, Deleted: r.deleted}
}

// newer reports whether r orders after held.
func (r record) newer(held record) bool {
	if r.stamp != held.stamp {
		return r.stamp > held.stamp
	}
	return r.origin > held.origin
}

// Heard is told each write a copy keeps from another copy, so what reads the copy
// through an index of its own (Cache) counts what other nodes wrote.
type Heard interface {
	Heard(key string, value []byte, deleted bool)
}

// Links is how a replicated cache's copies reach each other. The service that
// holds the cache provides them (Pubsub).
type Links interface {
	// Publish sends w to the other copies.
	Publish(ctx context.Context, w *cachev1.Write) error
	// Pull is what the other copies of cache hold. None is no other copy yet.
	Pull(ctx context.Context, cache string) ([]*cachev1.Write, error)
}

// Clock is what a replicated cache stamps its writes with.
type Clock interface {
	Now() time.Time
}

// Replica is one node's copy of a replicated cache.
type Replica struct {
	// Name is the cache's, the same on every node.
	Name string
	// Self is this node's peer id.
	Self  string
	Links Links
	Clock Clock
	// Resync is how often the copy pulls the others' again. Zero is
	// DefaultResync.
	Resync time.Duration
}

const (
	// DefaultResync is how often a copy pulls the others'.
	DefaultResync = time.Minute
	// forgetDeletes is how long a delete is remembered.
	forgetDeletes = 10 * time.Minute
)

var ErrClosed = errors.New("cache: the replicated cache is closed")

// Replicate opens this node's copy of a replicated cache, holding what the other
// copies hold once it returns. A copy that cannot be reached is pulled from at the
// next resync.
func Replicate(ctx context.Context, r Replica) (*Replicated, error) {
	if r.Name == "" || r.Self == "" || r.Links == nil || r.Clock == nil {
		return nil, errors.New("cache: a replica needs its name, its node, its links and a clock")
	}
	if r.Resync == 0 {
		r.Resync = DefaultResync
	}
	c := &Replicated{name: r.Name, self: r.Self, links: r.Links, clock: r.Clock, entries: map[string]record{}, stop: make(chan struct{}), done: make(chan struct{})}
	if err := c.Sync(ctx); err != nil {
		return nil, err
	}
	go c.resync(r.Resync)
	return c, nil
}

func (c *Replicated) resync(every time.Duration) {
	defer close(c.done)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), every)
			c.Sync(ctx)
			cancel()
		}
	}
}

// Close stops the copy's resync. What it holds stays readable.
func (c *Replicated) Close() error {
	select {
	case <-c.stop:
	default:
		close(c.stop)
	}
	<-c.done
	return nil
}

// Sync pulls what the other copies hold, and forgets deletes old enough.
func (c *Replicated) Sync(ctx context.Context) error {
	ws, err := c.links.Pull(ctx, c.name)
	if err != nil {
		return err
	}
	for _, w := range ws {
		c.Apply(w)
	}
	c.forget()
	return nil
}

func (c *Replicated) forget() {
	horizon := c.clock.Now().Add(-forgetDeletes).UnixNano()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, r := range c.entries {
		if r.deleted && r.stamp < horizon {
			delete(c.entries, k)
		}
	}
}

// Apply keeps w when it is newer than what the copy holds of its key; a write to
// another cache is not this one's.
func (c *Replicated) Apply(w *cachev1.Write) {
	if w.GetCache() != c.name || w.GetKey() == "" {
		return
	}
	r := recordOf(w)
	c.mu.Lock()
	if held, ok := c.entries[w.GetKey()]; ok && !r.newer(held) {
		c.mu.Unlock()
		return
	}
	c.entries[w.GetKey()] = r
	heard := c.heard
	c.mu.Unlock()
	if heard != nil {
		heard.Heard(w.GetKey(), slices.Clone(r.value), r.deleted)
	}
}

// hear tells h every write the copy keeps from another from now on.
func (c *Replicated) hear(h Heard) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.heard = h
}

// Writes is every write the copy holds, deletes included, for another copy.
func (c *Replicated) Writes() []*cachev1.Write {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*cachev1.Write, 0, len(c.entries))
	for k, r := range c.entries {
		out = append(out, r.write(c.name, k))
	}
	return out
}

func (c *Replicated) write(ctx context.Context, key string, value []byte, deleted bool) error {
	if key == "" {
		return ErrNoKey
	}
	select {
	case <-c.stop:
		return ErrClosed
	default:
	}
	r := record{value: slices.Clone(value), stamp: c.clock.Now().UnixNano(), origin: c.self, deleted: deleted}
	c.mu.Lock()
	if held, ok := c.entries[key]; ok && held.stamp >= r.stamp {
		r.stamp = held.stamp + 1
	}
	c.entries[key] = r
	c.mu.Unlock()
	return c.links.Publish(ctx, r.write(c.name, key))
}

func (c *Replicated) Get(_ context.Context, key string) ([]byte, bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	r, ok := c.entries[key]
	if !ok || r.deleted {
		return nil, false, nil
	}
	return slices.Clone(r.value), true, nil
}

func (c *Replicated) Put(ctx context.Context, key string, value []byte) error {
	return c.write(ctx, key, value, false)
}

func (c *Replicated) Delete(ctx context.Context, key string) error {
	return c.write(ctx, key, nil, true)
}

// List is the keys under prefix that hold an entry, in byte order.
func (c *Replicated) List(_ context.Context, prefix string) ([]string, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var keys []string
	for k, r := range c.entries {
		if !r.deleted && strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys, nil
}
