package primitives

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	pkgcache "github.com/taubyte/tau/pkg/cache"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// A cache is held in memory and never persisted (D38, D39): brought up on the first
// call that names it, let go by the lifecycle pass once nothing in it is live, and
// brought up again, empty or pulled from the other copies, by the next call. Where
// its entries live is its consensus:
//
//	crdt, gossip     a copy on every primitives node that uses it, each write taken
//	                 where it arrives and published to the others (pkg/cache.Replicated)
//	raft             one holder, the namespace's leader, and every call goes there;
//	                 with `replicated`, the holder's writes reach a copy on every node
//	                 that reads it, and reads are answered there
//
// Under gossip a copy is kept exactly as under crdt, which is more than gossip
// promises. Under raft the holder keeps its entries in memory alone: a new leader
// starts empty, and one that sees it no longer leads lets its entries go (sweep).
// Without a leadership term from pkg/raft, a node that loses and regains the lead
// between two passes serves what it held before; a term on raft.Cluster would close
// that.
//
// Each instance of a cache declaring `instances:` is a cache of its own, under a
// prefix carrying the instance; the worker admitted it before the call was sent.
//
// The encryption key a cache may name is read by nothing: entries never leave memory
// but to cross the swarm, whose CA is the boundary.

const (
	cacheKind = specs.KindCache
	cacheRaft = specs.CacheConsensusRaft
)

// cached is one cache as its author wrote it.
type cached struct {
	spec       Spec
	config     pkgcache.Config
	replicated bool
}

// held reports whether a call on this cache is answered only by the namespace's
// leader: a raft cache's writes always, its reads unless every node keeps a copy.
func (c cached) held(write bool) bool {
	return c.spec.Consensus == cacheRaft && (write || !c.replicated)
}

// copied reports whether the cache's nodes keep copies linked to each other.
func (c cached) copied() bool { return c.spec.Consensus != cacheRaft || c.replicated }

func (d *declarations) cache(ctx context.Context, ref address) (cached, error) {
	if err := ref.valid(); err != nil {
		return cached{}, err
	}
	project, _, err := d.projects.At(ctx, manifests.Deployment{Project: ref.project, Environment: ref.environment})
	if err != nil {
		return cached{}, fmt.Errorf("primitives: reading %s/%s: %w", ref.project, ref.environment, err)
	}
	kind, scope, name, held := project.Locate(ref.id)
	if !held {
		return cached{}, fmt.Errorf("%w: %s", ErrNotDeclared, ref.id)
	}
	if kind != cacheKind {
		return cached{}, fmt.Errorf("%w: %s is a %s", ErrNotACache, ref.id, kind)
	}
	resource, _, err := project.Resource(scope, kind, name)
	if err != nil {
		return cached{}, fmt.Errorf("%w: %s: %w", ErrNotDeclared, ref.id, err)
	}
	declared := specs.ReadCache(resource)
	switch many := declared.Instances.Admission != ""; {
	case many && ref.instance == "":
		return cached{}, fmt.Errorf("%w: %s", ErrNoInstance, ref.id)
	case !many && ref.instance != "":
		return cached{}, fmt.Errorf("%w: %s asked as %q", ErrInstanceUndeclared, ref.id, ref.instance)
	}
	out := cached{
		spec: Spec{
			Project: ref.project, Environment: ref.environment, Type: cacheKind, Name: ref.id,
			Consensus: declared.Consensus,
		},
		config: pkgcache.Config{Size: declared.Size},
	}
	out.config.Prefix = out.spec.Prefix()
	if ref.instance != "" {
		out.config.Prefix += "/" + ref.instance
	}
	if declared.Ttl != nil {
		out.config.TTL = *declared.Ttl
	}
	if declared.Replicated != nil {
		out.replicated = *declared.Replicated
	}
	if err := keepsConsensus(out.spec.Consensus); err != nil {
		return cached{}, err
	}
	return out, nil
}

// keepsConsensus refuses a consensus this service does not keep: one the vocabulary
// declares before this service learned it, since a value outside the declared set
// never loads at all.
func keepsConsensus(consensus string) error {
	switch consensus {
	case cacheRaft, specs.CacheConsensusCrdt, specs.CacheConsensusGossip:
		return nil
	}
	return fmt.Errorf("%w: cache asks for %q", ErrConsensusUnserved, consensus)
}

// caches is every cache this node holds, by prefix.
type caches struct {
	service *server
	copies  *pkgcache.Copies

	mu    sync.Mutex
	links pkgcache.Links
	held  map[string]*holding
}

// holding is one cache this node holds: the entries, and what they live in: the copy
// linked to the others' when the cache's nodes keep copies, else memory of this
// node's alone, the leader's.
type holding struct {
	config     pkgcache.Config
	cache      *pkgcache.Cache
	copy       *pkgcache.Replicated
	mem        *pkgcache.MemStore
	leaderOnly bool
}

// stamps is the service's clock as a replicated copy stamps its writes.
type stamps struct{ s *server }

func (c stamps) Now() time.Time { return c.s.now() }

// link is the links this node's copies reach each other through, once it serves.
func (c *caches) link(l pkgcache.Links) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.links = l
}

// open is the cache a call names, brought up when this node holds none of it. A call
// only the leader answers is refused elsewhere with the leader's name.
func (c *caches) open(ctx context.Context, at address, write bool) (*pkgcache.Cache, error) {
	if c.service.closed.Load() {
		return nil, ErrClosed
	}
	d, err := c.service.declare.cache(ctx, at)
	if err != nil {
		return nil, err
	}
	if d.held(write) {
		cluster, err := c.service.consensus()
		if err != nil {
			return nil, err
		}
		if err := c.service.writable(cluster); err != nil {
			c.drop(d.config.Prefix)
			return nil, err
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.held[d.config.Prefix]
	switch {
	case ok && h.config == d.config:
		return h.cache, nil
	case ok:
		// A redeploy that changed the ttl or the size: the same entries, counted again
		// under the new ones.
		reopened, err := c.over(ctx, h, d.config)
		if err != nil {
			return nil, err
		}
		h.config, h.cache = d.config, reopened
		return reopened, nil
	}

	h = &holding{config: d.config, leaderOnly: d.held(false)}
	if !d.copied() {
		h.mem = pkgcache.NewMemStore()
	} else {
		if c.links == nil {
			return nil, ErrNoLinks
		}
		h.copy, err = pkgcache.Replicate(ctx, pkgcache.Replica{
			Name: d.config.Prefix, Self: c.service.host.ID().String(), Links: c.links, Clock: stamps{c.service},
		})
		if err != nil {
			return nil, err
		}
		c.copies.Hold(h.copy)
	}
	h.cache, err = c.over(ctx, h, d.config)
	if err != nil {
		c.release(d.config.Prefix, h)
		return nil, err
	}
	if c.held == nil {
		c.held = map[string]*holding{}
	}
	c.held[d.config.Prefix] = h
	return h.cache, nil
}

// over is a cache over what h keeps its entries in.
func (c *caches) over(ctx context.Context, h *holding, cfg pkgcache.Config) (*pkgcache.Cache, error) {
	opts := pkgcache.WithClock(c.service.now)
	if h.copy != nil {
		return pkgcache.OpenReplicated(ctx, h.copy, cfg, opts)
	}
	return pkgcache.Open(ctx, h.mem, cfg, opts)
}

// sweep lets go of every cache nothing in is live, and of every cache this node held
// for a leadership it no longer has.
func (c *caches) sweep(leading bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, h := range c.held {
		if h.cache.Spent() || (h.leaderOnly && !leading) {
			c.release(name, h)
		}
	}
}

// drop lets go of the cache called name, when this node holds it.
func (c *caches) drop(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h, ok := c.held[name]; ok {
		c.release(name, h)
	}
}

// release lets go of one cache; the caller holds c.mu.
func (c *caches) release(name string, h *holding) {
	delete(c.held, name)
	if h.copy != nil {
		c.copies.Release(name)
		h.copy.Close()
	}
}

// close lets go of every cache.
func (c *caches) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, h := range c.held {
		c.release(name, h)
	}
}

// The four operations, which both arms call.

func (s *server) cacheGet(ctx context.Context, at address, key string) ([]byte, error) {
	c, err := s.caches.open(ctx, at, false)
	if err != nil {
		return nil, err
	}
	value, err := c.Get(ctx, key)
	return value, cacheRefusal(err)
}

func (s *server) cachePut(ctx context.Context, at address, key string, value []byte) error {
	c, err := s.caches.open(ctx, at, true)
	if err != nil {
		return err
	}
	return cacheRefusal(c.Put(ctx, key, value))
}

func (s *server) cacheDelete(ctx context.Context, at address, key string) error {
	c, err := s.caches.open(ctx, at, true)
	if err != nil {
		return err
	}
	return cacheRefusal(c.Delete(ctx, key))
}

func (s *server) cacheList(ctx context.Context, at address, prefix string) ([]string, error) {
	c, err := s.caches.open(ctx, at, false)
	if err != nil {
		return nil, err
	}
	keys, err := c.List(ctx, prefix)
	return keys, cacheRefusal(err)
}

// cacheRefusal is pkg/cache's refusal as this service names it.
func cacheRefusal(err error) error {
	switch {
	case errors.Is(err, pkgcache.ErrNotFound):
		return fmt.Errorf("%w: %w", ErrNoEntry, err)
	case errors.Is(err, pkgcache.ErrTooLarge):
		return fmt.Errorf("%w: %w", ErrTooLarge, err)
	case errors.Is(err, pkgcache.ErrNoKey):
		return fmt.Errorf("%w: %w", ErrNoKey, err)
	}
	return err
}
