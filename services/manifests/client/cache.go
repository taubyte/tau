package client

import (
	"context"
	"time"

	"github.com/taubyte/tau/pkg/objectcache"
)

// DefaultTTL is the deploy propagation budget: how long an answer nothing watches
// may be trusted.
const DefaultTTL = 5 * time.Second

// Cache is compiled projects read through a Source and kept, each parsed as T.
type Cache[T any] = objectcache.Cache[Deployment, ObjectID, Pointer, T]

// NewCache is a Cache over source.
func NewCache[T any](source Source, parse func([]byte) (T, error), opts ...objectcache.Option) (*Cache[T], error) {
	if source == nil {
		return nil, objectcache.ErrNoSource
	}
	return objectcache.New[Deployment, ObjectID, Pointer](deployments{source}, parse, opts...)
}

// deployments is a Source read by Deployment.
type deployments struct{ source Source }

func (d deployments) Resolve(ctx context.Context, at Deployment) (Pointer, error) {
	return d.source.Resolve(ctx, at.Project, at.Environment)
}

func (d deployments) Object(ctx context.Context, id ObjectID) ([]byte, error) {
	return d.source.Object(ctx, id)
}
