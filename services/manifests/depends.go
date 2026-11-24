package manifests

import (
	"context"

	"github.com/taubyte/tau/pkg/protocolcache"
)

// Recorded is r reading through a store that notes what each read touches, and that
// note: what a reader's cached answer depends on. It is for one read at a time: a
// read is a sequence of store calls, and the note is what they were.
func (r *State) Recorded() (*State, *protocolcache.Depends) {
	d := &protocolcache.Depends{}
	return &State{store: recording{Store: r.store, d: d}, clock: r.clock}, d
}

type recording struct {
	Store
	d *protocolcache.Depends
}

func (s recording) Get(ctx context.Context, key string) ([]byte, bool, error) {
	s.d.Read(key)
	return s.Store.Get(ctx, key)
}

func (s recording) List(ctx context.Context, prefix string) ([]string, error) {
	s.d.Listed(prefix)
	return s.Store.List(ctx, prefix)
}
