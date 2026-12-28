package primitives

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	pkgcache "github.com/taubyte/tau/pkg/cache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// A cache is held in memory and never persisted: brought up on the first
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
// promises. Under raft the holder keeps its entries in memory alone, for one
// leadership: its member of the group, in one term (raft.Leadership). A call opens
// the entries of the leadership this node holds as the call is made, a new one
// starting empty, and its answer is given only if this node still holds that
// leadership once the call has run. So a node that loses the lead and wins it back
// starts empty however soon it does, and what an earlier leadership kept is let go
// by the next call or lifecycle pass (sweep).
//
// That is leadership as this node sees it, not a quorum read. A leader cut off from
// its group that has not yet seen it lost the lead answers from its entries until it
// does, while the group's new leader answers from entries of its own.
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

// mode is how a node holds a cache: whether only the leader answers from its
// entries, and whether they are a copy linked to the other nodes' copies.
type mode struct{ leaderOnly, copied bool }

func (c cached) mode() mode { return mode{leaderOnly: c.held(false), copied: c.copied()} }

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
// node's alone, the leader's, for the leadership it was brought up under.
type holding struct {
	config pkgcache.Config
	mode   mode
	lead   raft.Leadership
	cache  *pkgcache.Cache
	copy   *pkgcache.Replicated
	mem    *pkgcache.MemStore
}

// serves says h is what a call finds of a cache held as m, the call opened under
// lead when only the leader answers.
func (h *holding) serves(m mode, lead raft.Leadership) bool {
	return h.mode == m && (!m.leaderOnly || h.lead == lead)
}

// stale says h is entries this node holds as leader, for a leadership other than
// lead or while it leads in none.
func (h *holding) stale(lead raft.Leadership, leads bool) bool {
	return h.mode.leaderOnly && (!leads || h.lead != lead)
}

// opened is the cache a call is answered from and, when only the leader answers
// from it, the leadership the call opened it under.
type opened struct {
	*pkgcache.Cache
	cluster raft.Cluster
	lead    raft.Leadership
}

// current refuses a call opened under a leadership this node no longer holds.
func (o opened) current() error {
	if o.cluster == nil {
		return nil
	}
	if lead, leads := o.cluster.Leadership(); leads && lead == o.lead {
		return nil
	}
	return ErrLeadMoved
}

// answered is the outcome of a call made on o, refused when this node no longer holds
// the leadership it opened o under: the outcome came from entries no later leadership
// keeps. A write so refused is uncertain, not undone: it may have replaced an entry
// or refreshed its ttl and its place in eviction, and its retry may delete or replace
// what another call wrote in between, as any cache write a caller retries.
func (o opened) answered(write bool, err error) error {
	moved := o.current()
	switch {
	case moved != nil && write:
		return fmt.Errorf("%w: %w", moved, ErrUncertain)
	case moved != nil:
		return moved
	}
	return cacheRefusal(err)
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
// only the leader answers is refused elsewhere with the leader's name. One only the
// leader answers from its entries is opened on those of the leadership this node
// holds as the call is made.
func (c *caches) open(ctx context.Context, at address, write bool) (opened, error) {
	if c.service.closed.Load() {
		return opened{}, ErrClosed
	}
	d, err := c.service.declare.cache(ctx, at)
	if err != nil {
		return opened{}, err
	}
	var o opened
	if d.held(write) {
		cluster, err := c.service.consensus()
		if err != nil {
			return opened{}, err
		}
		lead, leads := cluster.Leadership()
		if !leads {
			c.drop(d.config.Prefix, cluster)
			return opened{}, c.service.notLeading(cluster)
		}
		if d.mode().leaderOnly {
			o.cluster, o.lead = cluster, lead
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.held[d.config.Prefix]
	if !ok || !h.serves(d.mode(), o.lead) {
		// Held another way, after a redeploy, or for another leadership: let go and
		// brought up anew. A call opened under a leadership already over is refused
		// instead, so a late one never lets go of what a later one brought up.
		if err := o.current(); err != nil {
			return opened{}, err
		}
		if ok {
			c.release(d.config.Prefix, h)
		}
		return c.bringUp(ctx, d, o)
	}
	if h.config != d.config {
		// A redeploy that changed the ttl or the size: the same entries, counted again
		// under the new ones.
		reopened, err := c.over(ctx, h, d.config)
		if err != nil {
			return opened{}, err
		}
		h.config, h.cache = d.config, reopened
	}
	o.Cache = h.cache
	return o, nil
}

// bringUp holds the cache d declares, empty or pulled from the other copies, for the
// leadership o was opened under when only the leader answers from it; the caller
// holds c.mu.
func (c *caches) bringUp(ctx context.Context, d cached, o opened) (opened, error) {
	var err error
	h := &holding{config: d.config, mode: d.mode(), lead: o.lead}
	if !h.mode.copied {
		h.mem = pkgcache.NewMemStore()
	} else {
		if c.links == nil {
			return opened{}, ErrNoLinks
		}
		h.copy, err = pkgcache.Replicate(ctx, pkgcache.Replica{
			Name: d.config.Prefix, Self: c.service.host.ID().String(), Links: c.links, Clock: stamps{c.service},
		})
		if err != nil {
			return opened{}, err
		}
		c.copies.Hold(h.copy)
	}
	h.cache, err = c.over(ctx, h, d.config)
	if err != nil {
		c.release(d.config.Prefix, h)
		return opened{}, err
	}
	if c.held == nil {
		c.held = map[string]*holding{}
	}
	c.held[d.config.Prefix] = h
	o.Cache = h.cache
	return o, nil
}

// over is a cache over what h keeps its entries in.
func (c *caches) over(ctx context.Context, h *holding, cfg pkgcache.Config) (*pkgcache.Cache, error) {
	opts := pkgcache.WithClock(c.service.now)
	if h.copy != nil {
		return pkgcache.OpenReplicated(ctx, h.copy, cfg, opts)
	}
	return pkgcache.Open(ctx, h.mem, cfg, opts)
}

// sweep lets go of every cache nothing in is live, and of every cache this node holds
// as leader for a leadership it no longer holds. The leadership is read as the
// pass decides, so a cache brought up under the one this node holds then is kept.
// cluster is nil on a node whose group has not formed, which leads in none.
func (c *caches) sweep(cluster raft.Cluster) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var (
		lead  raft.Leadership
		leads bool
	)
	if cluster != nil {
		lead, leads = cluster.Leadership()
	}
	for name, h := range c.held {
		if h.cache.Spent() || h.stale(lead, leads) {
			c.release(name, h)
		}
	}
}

// drop lets go of the cache called name when this node holds it as leader for a
// leadership it no longer holds, read as it decides: never one a later call brought
// up under the leadership this node holds now.
func (c *caches) drop(name string, cluster raft.Cluster) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.held[name]
	if !ok || !h.mode.leaderOnly {
		return
	}
	if lead, leads := cluster.Leadership(); h.stale(lead, leads) {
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

// The four operations, which both arms call. On a cache only the leader answers
// from, each is answered once it has run only if this node still holds the
// leadership it opened the cache under.

func (s *server) cacheGet(ctx context.Context, at address, key string) ([]byte, error) {
	c, err := s.caches.open(ctx, at, false)
	if err != nil {
		return nil, err
	}
	value, err := c.Get(ctx, key)
	if err = c.answered(false, err); err != nil {
		return nil, err
	}
	return value, nil
}

func (s *server) cachePut(ctx context.Context, at address, key string, value []byte) error {
	c, err := s.caches.open(ctx, at, true)
	if err != nil {
		return err
	}
	return c.answered(true, c.Put(ctx, key, value))
}

func (s *server) cacheDelete(ctx context.Context, at address, key string) error {
	c, err := s.caches.open(ctx, at, true)
	if err != nil {
		return err
	}
	return c.answered(true, c.Delete(ctx, key))
}

func (s *server) cacheList(ctx context.Context, at address, prefix string) ([]string, error) {
	c, err := s.caches.open(ctx, at, false)
	if err != nil {
		return nil, err
	}
	keys, err := c.List(ctx, prefix)
	if err = c.answered(false, err); err != nil {
		return nil, err
	}
	return keys, nil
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
