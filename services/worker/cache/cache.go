// Package cache backs `taubyte:cache/store`: the wasm tier's four methods on the cache
// a grant names, asked of the primitives service, which holds every cache in memory
// and reads its ttl, size and consensus from the compiled project (services/primitives
// cache.go). This node keeps none.
package cache

import (
	"context"
	"errors"

	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	primitives "github.com/taubyte/tau/services/primitives/client"
)

// Caches is the adapter. Construct it with New.
type Caches struct{ asked primitives.Caches }

var _ wasmtier.Caches = (*Caches)(nil)

// New wires the adapter over what asks the primitives service.
func New(asked primitives.Caches) (*Caches, error) {
	if asked == nil {
		return nil, errors.New("cache: nothing to ask the primitives service through")
	}
	return &Caches{asked: asked}, nil
}

// Open is the cache one grant names. Nothing is asked until the first call.
func (c *Caches) Open(_ context.Context, grant invoke.Grant) (wasmtier.Cache, error) {
	return named{asked: c.asked, grant: grant}, nil
}

// named is one cache, by its grant.
type named struct {
	asked primitives.Caches
	grant invoke.Grant
}

func (n named) Get(ctx context.Context, key string) ([]byte, error) {
	return n.asked.CacheGet(ctx, n.grant, key)
}

func (n named) Put(ctx context.Context, key string, value []byte) error {
	return n.asked.CachePut(ctx, n.grant, key, value)
}

func (n named) Delete(ctx context.Context, key string) error {
	return n.asked.CacheDelete(ctx, n.grant, key)
}

func (n named) List(ctx context.Context, prefix string) ([]string, error) {
	return n.asked.CacheList(ctx, n.grant, prefix)
}
