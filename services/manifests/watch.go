package manifests

import (
	"context"
	"net/http"

	"github.com/taubyte/tau/pkg/protocolcache"
)

// watch.go is what manifests' readers' cache needs of manifests itself: a read
// bound to what it was read from. The cache and its subscription are
// pkg/protocolcache; which refusals a reader may cache is client.Answers.

// boundRead answers read and, when the request names a session here, binds the
// answer to what the read touched.
func boundRead[T any](s *server, h http.Header, read func(*State) (T, error)) (T, bool, error) {
	return protocolcache.Bound(s.watches, h, func() (T, protocolcache.Depends, error) {
		rec, d := s.reg.Recorded()
		v, err := read(rec)
		return v, *d, err
	})
}

// observed is a store whose writes are heard by the watches as they are made: a
// manifests over a database also hears them from its observer, which only fires an
// entry already released, and one over a MemStore hears them nowhere else.
type observed struct {
	Store
	w *protocolcache.Server
}

func (o observed) Delete(ctx context.Context, key string) error {
	err := o.Store.Delete(ctx, key)
	if err == nil {
		o.w.Changed(key)
	}
	return err
}

func (o observed) Put(ctx context.Context, key string, value []byte) error {
	err := o.Store.Put(ctx, key, value)
	if err == nil {
		o.w.Changed(key)
	}
	return err
}
