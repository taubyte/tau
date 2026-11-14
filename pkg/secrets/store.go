package secrets

import (
	"context"
	"errors"
	"strings"
)

// Store is where a service keeps its secrets, sealed: an interface over whatever
// backend the service chooses. Secrets hands it a name and sealed bytes, and never
// asks how they are kept or how names are laid out.
type Store interface {
	// Get is a secret's sealed bytes; ErrNotFound when it is not set.
	Get(ctx context.Context, name string) ([]byte, error)
	Put(ctx context.Context, name string, sealed []byte) error
	// Replace writes sealed only while the secret still holds old, and is
	// ErrChanged otherwise. Rotation re-encrypts through it, so a re-encrypted
	// value never lands over one set meanwhile; how a backend makes that hold --
	// a transaction, or a layout where the two writes cannot meet -- is its own.
	Replace(ctx context.Context, name string, old, sealed []byte) error
	// Delete removes a secret; removing one that is not set is nothing.
	Delete(ctx context.Context, name string) error
	// List is the names starting with prefix, sorted.
	List(ctx context.Context, prefix string) ([]string, error)
}

var (
	// ErrInvalid is an empty owner, key or name.
	ErrInvalid = errors.New("secrets: an owner, a key and a name are each non-empty, and a key's segments hold no '/'")
	// ErrNotFound is a secret that is not set.
	ErrNotFound = errors.New("secrets: not set")
	// ErrChanged is a Replace whose secret no longer holds what it was told.
	ErrChanged = errors.New("secrets: the secret changed")
)

// keyName is a key's name as the keyring keeps it: the service's own name for it,
// split on '/' into segments.
func keyName(key string) ([]string, error) {
	segments := strings.Split(key, "/")
	for _, s := range segments {
		if s == "" || s == "." || s == ".." {
			return nil, ErrInvalid
		}
	}
	return segments, nil
}
