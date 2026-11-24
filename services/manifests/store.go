package manifests

import (
	"context"
	"errors"
	"fmt"

	ds "github.com/ipfs/go-datastore"

	"github.com/taubyte/tau/core/kvdb"
)

// Replication is entirely kvdb's: a node handed this store is a replica of the whole
// manifests, one handed a MemStore is a single-node development manifests. The key
// space is pkg/manifests', untouched; a prefix would orphan every existing pointer
// if it ever changed.

// NewKVStore adapts a kvdb to what pkg/manifests needs.
func NewKVStore(db kvdb.Instance) (Store, error) {
	if db == nil {
		return nil, errors.New("manifests: no database to store into")
	}
	return kvStore{db}, nil
}

type kvStore struct{ db kvdb.Instance }

// Get separates "not there" from "could not look", so Resolve never reports an
// unreachable swarm as never deployed.
func (s kvStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	v, err := s.db.Get(ctx, key)
	switch {
	case err == nil:
		return v, true, nil
	case errors.Is(err, ds.ErrNotFound):
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("manifests: reading %s: %w", key, err)
	}
}

// List is kvdb's own prefix listing. Nothing under the prefix is an empty list,
// not an error.
func (s kvStore) List(ctx context.Context, prefix string) ([]string, error) {
	keys, err := s.db.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("manifests: listing %s: %w", prefix, err)
	}
	return keys, nil
}

func (s kvStore) Put(ctx context.Context, key string, value []byte) error {
	if err := s.db.Put(ctx, key, value); err != nil {
		return fmt.Errorf("manifests: writing %s: %w", key, err)
	}
	return nil
}

func (s kvStore) Delete(ctx context.Context, key string) error {
	if err := s.db.Delete(ctx, key); err != nil {
		return fmt.Errorf("manifests: deleting %s: %w", key, err)
	}
	return nil
}
