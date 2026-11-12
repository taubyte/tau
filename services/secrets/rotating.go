package secrets

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Rotating is one of the cloud's keys as a service reads it from the vault: the
// newest version and the one it replaced, each made into what the service uses
// and named by an id that what it makes carries (a token's kid, a hash's pepper
// id), so whatever either version made is checked by the version that made it.
// It never writes: the cloud's keys are generated with its configuration and
// written at init (D107), and a new version, written by a deploy, is how a key
// changes.
//
// The vault is read again Reread after the last read, to take up a new version,
// and for an id not held once the last read is Missed old: an id anyone may send
// must not make every request a vault read.
type Rotating[T any] struct {
	vault Versioned
	name  string
	kind  Kind[T]
	clock Clock

	mu       sync.Mutex
	versions []held[T]
	read     time.Time
}

// Versioned is the vault as Rotating reads it: CloudVault.
type Versioned interface {
	Get(ctx context.Context, name string) ([]byte, error)
	Previous(ctx context.Context, name string) ([]byte, time.Time, error)
}

// Kind is what one key's raw value becomes, and the id it is named by.
type Kind[T any] interface {
	Parse(raw []byte) (T, string, error)
}

type Clock interface {
	Now() time.Time
}

const (
	Reread = time.Minute
	Missed = 5 * time.Second
)

// ErrUnknownVersion is an id neither version the vault holds has.
var ErrUnknownVersion = errors.New("secrets: no version of the key has that id")

type held[T any] struct {
	id  string
	key T
}

func NewRotating[T any](v Versioned, name string, k Kind[T], c Clock) *Rotating[T] {
	return &Rotating[T]{vault: v, name: name, kind: k, clock: c}
}

// load reads the newest version and the one it replaced. r.mu is held.
func (r *Rotating[T]) load(ctx context.Context) error {
	raw, err := r.vault.Get(ctx, r.name)
	if err != nil {
		return fmt.Errorf("reading %s from the secrets service: %w", r.name, err)
	}
	key, id, err := r.kind.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", r.name, err)
	}
	versions := []held[T]{{id, key}}
	prev, _, err := r.vault.Previous(ctx, r.name)
	switch {
	case errors.Is(err, ErrNotSet):
	case err != nil:
		return fmt.Errorf("reading the previous %s from the secrets service: %w", r.name, err)
	default:
		if key, pid, err := r.kind.Parse(prev); err == nil && pid != id {
			versions = append(versions, held[T]{pid, key})
		}
	}
	r.versions, r.read = versions, r.clock.Now()
	return nil
}

// Current is the newest version and its id, read again once Reread old. A
// vault that cannot answer then leaves the version held in use.
func (r *Rotating[T]) Current(ctx context.Context) (string, T, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.versions) == 0 || r.clock.Now().Sub(r.read) >= Reread {
		if err := r.load(ctx); err != nil {
			if len(r.versions) == 0 {
				var zero T
				return "", zero, err
			}
			r.read = r.clock.Now()
		}
	}
	return r.versions[0].id, r.versions[0].key, nil
}

// Named is the version id names, read again once Reread old like Current, so a
// version replaced twice stops being accepted; and for an id not held once the
// last read is Missed old.
func (r *Rotating[T]) Named(ctx context.Context, id string) (T, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var zero T
	if len(r.versions) > 0 && r.clock.Now().Sub(r.read) >= Reread {
		if err := r.load(ctx); err != nil {
			r.read = r.clock.Now()
		}
	}
	for range 2 {
		for _, v := range r.versions {
			if v.id == id {
				return v.key, nil
			}
		}
		if len(r.versions) > 0 && r.clock.Now().Sub(r.read) < Missed {
			break
		}
		if err := r.load(ctx); err != nil {
			return zero, err
		}
	}
	return zero, ErrUnknownVersion
}

// All is every version held, newest first, the vault read again once Reread
// old.
func (r *Rotating[T]) All(ctx context.Context) ([]T, error) {
	if _, _, err := r.Current(ctx); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]T, len(r.versions))
	for i, v := range r.versions {
		out[i] = v.key
	}
	return out, nil
}
