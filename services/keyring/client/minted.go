package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/taubyte/tau/p2p/rpc"
)

// Kind is a key a service makes for itself: how a new one is made, and how a kept
// one is read back into what the service uses, with the id its users name it by
// (a token's kid, a hash's pepper id). raw is cleared once Parse returns, so a T
// holding bytes holds its own copy.
type Kind[T any] interface {
	Mint() ([]byte, error)
	Parse(raw []byte) (T, string, error)
}

// recheck is how long the versions read are trusted before they are listed again,
// so nodes that minted at once converge on the newest.
const recheck = time.Minute

// arrival is how long Named waits for a version it has not read: another node may
// have minted it a moment ago, and it reaches this node's store as it replicates.
// At most waitingMax reads wait at once, since an id can come from outside the
// cloud (a token's kid); past that a read is refused at once.
const (
	arrival     = 3 * time.Second
	arrivalPoll = 50 * time.Millisecond
	waitingMax  = 8
)

// Minted is a key a service makes for itself and keeps among its secrets, sealed
// under key. Every version is a secret of its own, named <name>/<minted-at>-<id>:
// two nodes minting at once keep both, and every node takes the same one as the
// newest, the last in byte order. A version is never written over, so what was
// signed, hashed or sealed with any of them is still read by its id.
type Minted[T any] struct {
	secrets   *Secrets
	key, name string
	kind      Kind[T]

	waiting chan struct{}

	mu   sync.Mutex
	byID map[string]T
	// seen is each version's id by the secret it is kept as; ids are the versions
	// in byte order, newest last.
	seen   map[string]string
	ids    []string
	newest string
	read   time.Time
}

// ErrNoVersion is a version of a minted key nobody kept.
var ErrNoVersion = errors.New("secrets: no such version of the key")

// NewMinted is the key name of kind, kept by s under key.
func NewMinted[T any](s *Secrets, key, name string, kind Kind[T]) *Minted[T] {
	return &Minted[T]{secrets: s, key: key, name: name, kind: kind, waiting: make(chan struct{}, waitingMax), byID: map[string]T{}, seen: map[string]string{}}
}

// Current is the newest version and its id, minted when there is none.
func (m *Minted[T]) Current(ctx context.Context) (string, T, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.newest == "" || m.secrets.clock.Now().Sub(m.read) >= recheck {
		if err := m.load(ctx); err != nil && m.newest == "" {
			var zero T
			return "", zero, err
		}
	}
	if m.newest == "" {
		if err := m.mint(ctx); err != nil {
			var zero T
			return "", zero, err
		}
	}
	return m.newest, m.byID[m.newest], nil
}

// Named is the version id names, read again when it is not one already read: a
// version another node minted since, waited for while it arrives, and while one
// that has arrived does not open yet, since it opens once its ring does.
func (m *Minted[T]) Named(ctx context.Context, id string) (T, error) {
	v, err := m.named(ctx, id)
	if err == nil {
		return v, nil
	}
	select {
	case m.waiting <- struct{}{}:
	default:
		return v, err
	}
	defer func() { <-m.waiting }()
	tick := time.NewTicker(arrivalPoll)
	defer tick.Stop()
	for range arrival / arrivalPoll {
		select {
		case <-ctx.Done():
			return v, err
		case <-tick.C:
		}
		if v, err = m.named(ctx, id); err == nil {
			return v, nil
		}
	}
	return v, err
}

// named is the version id names, read again when it is not one already read: an
// error when it is not there, which is ErrNoVersion once every version kept was
// read, or why reading them failed.
func (m *Minted[T]) named(ctx context.Context, id string) (T, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.byID[id]; ok {
		return v, nil
	}
	loaded := m.load(ctx)
	if v, ok := m.byID[id]; ok {
		return v, nil
	}
	var zero T
	if loaded != nil {
		return zero, loaded
	}
	return zero, fmt.Errorf("%w: %s %s", ErrNoVersion, m.name, id)
}

// All is every version kept, oldest first.
func (m *Minted[T]) All(ctx context.Context) ([]T, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(ctx); err != nil {
		return nil, err
	}
	out := make([]T, 0, len(m.ids))
	for _, id := range m.ids {
		out = append(out, m.byID[id])
	}
	return out, nil
}

// load lists the versions kept, opening those not opened before, and takes the
// last in byte order as the newest. What it read is trusted until recheck only when
// no version failed to read for a failure to send again: one that may open the
// next time is asked for at the next call. m.mu is held.
func (m *Minted[T]) load(ctx context.Context) error {
	names, err := m.secrets.List(ctx, m.name+"/")
	if err != nil {
		return err
	}
	slices.Sort(names)
	var failures []error
	again := false
	ids := make([]string, 0, len(names))
	for _, name := range names {
		id, ok := m.seen[name]
		if !ok {
			if id, err = m.open(ctx, name); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", name, err))
				again = again || rpc.Reads{}.Again(err)
				continue
			}
		}
		ids = append(ids, id)
	}
	m.ids = ids
	if len(ids) > 0 {
		m.newest = ids[len(ids)-1]
	}
	if !again {
		m.read = m.secrets.clock.Now()
	}
	return errors.Join(failures...)
}

// open reads one version. m.mu is held.
func (m *Minted[T]) open(ctx context.Context, name string) (string, error) {
	raw, err := m.secrets.Get(ctx, name)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	v, id, err := m.kind.Parse(raw)
	if err != nil {
		return "", err
	}
	m.byID[id], m.seen[name] = v, id
	return id, nil
}

// mint makes a version, keeps it, and takes the newest kept after it: this one, or
// one another node minted at the same moment. m.mu is held.
func (m *Minted[T]) mint(ctx context.Context) error {
	raw, err := m.kind.Mint()
	if err != nil {
		return err
	}
	defer clear(raw)
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	name := fmt.Sprintf("%s/%0*d-%s", m.name, 20, m.secrets.clock.Now().UnixNano(), hex.EncodeToString(suffix))
	if err := m.secrets.Set(ctx, m.key, name, raw); err != nil {
		return err
	}
	if err := m.load(ctx); err != nil && m.newest == "" {
		return err
	}
	if m.newest == "" {
		return fmt.Errorf("secrets: %s was minted and is not read back", strings.TrimSuffix(m.name, "/"))
	}
	return nil
}
