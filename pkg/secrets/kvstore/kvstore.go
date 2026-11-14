// Package kvstore is pkg/secrets' Store over a replicated kvdb database.
package kvstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/pkg/secrets"
)

// Store is a service's sealed secrets in its replicated database.
//
// THE DATABASE KEEPS THE LAST WRITE PER KEY AND HAS NO TRANSACTIONS, so every
// write of a secret is an entry of its own, never written over another's:
//
//	/<name>/<written-at>-<id>[-deleted]
//
// The leading slash is the database's: it lists its keys as datastore keys.
//
// A read takes the newest entry. Replace rewrites only the entry it read, so a
// value set meanwhile, an entry of its own, still wins; a delete is an entry too,
// losing to a newer set and winning over an older one. Older entries are pruned.
type Store struct {
	db    kvdb.Instance
	clock Clock
}

// Clock is where a Store reads the time.
type Clock interface {
	Now() time.Time
}

// SystemClock is the machine's clock.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

var _ secrets.Store = (*Store)(nil)

// New is the secrets kept in db, each write stamped by clock.
func New(db kvdb.Instance, clock Clock) *Store { return &Store{db: db, clock: clock} }

// NameOf is the secret a database key is an entry of, for an observer of db, which
// hears keys without the leading slash a listing carries; either is read.
func NameOf(key string) (string, bool) {
	key = strings.TrimPrefix(key, "/")
	i := strings.LastIndex(key, "/")
	if i < 1 {
		return "", false
	}
	name := key[:i]
	if _, ok := parseEntry("/"+name+"/", "/"+key); !ok {
		return "", false
	}
	return name, true
}

const (
	deletedMark   = "-deleted"
	writtenDigits = 20
)

// entry is one write of a secret.
type entry struct {
	key       string
	writtenAt int64
	id        string
	deleted   bool
}

func (e entry) after(o entry) bool {
	if e.writtenAt != o.writtenAt {
		return e.writtenAt > o.writtenAt
	}
	return e.id > o.id
}

// parseEntry reads the entry key names below its secret's prefix.
func parseEntry(prefix, key string) (entry, bool) {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok || strings.Contains(rest, "/") {
		return entry{}, false
	}
	e := entry{key: key}
	rest, e.deleted = strings.CutSuffix(rest, deletedMark)
	at, id, ok := strings.Cut(rest, "-")
	if !ok || len(at) != writtenDigits || id == "" {
		return entry{}, false
	}
	writtenAt, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return entry{}, false
	}
	e.writtenAt, e.id = writtenAt, id
	return e, true
}

// newEntry is a write of name made now, with an id of its own.
func (s *Store) newEntry(name string, deleted bool) (entry, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return entry{}, err
	}
	e := entry{writtenAt: s.clock.Now().UnixNano(), id: hex.EncodeToString(raw), deleted: deleted}
	e.key = "/" + name + "/" + fmt.Sprintf("%0*d", writtenDigits, e.writtenAt) + "-" + e.id
	if deleted {
		e.key += deletedMark
	}
	return e, nil
}

// entries is every entry of one secret, newest last.
func (s *Store) entries(ctx context.Context, name string) ([]entry, error) {
	prefix := "/" + name + "/"
	keys, err := s.db.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := make([]entry, 0, len(keys))
	for _, k := range keys {
		if e, ok := parseEntry(prefix, k); ok {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b entry) int {
		switch {
		case a.after(b):
			return 1
		case b.after(a):
			return -1
		}
		return 0
	})
	return out, nil
}

// newest is a secret's newest entry and its value; ErrNotFound when it has none,
// or its newest is a delete.
func (s *Store) newest(ctx context.Context, name string) (entry, []byte, error) {
	all, err := s.entries(ctx, name)
	if err != nil {
		return entry{}, nil, err
	}
	if len(all) == 0 || all[len(all)-1].deleted {
		return entry{}, nil, secrets.ErrNotFound
	}
	e := all[len(all)-1]
	v, err := s.db.Get(ctx, e.key)
	if err != nil {
		return entry{}, nil, fmt.Errorf("reading %s: %w", e.key, err)
	}
	return e, v, nil
}

func (s *Store) Get(ctx context.Context, name string) ([]byte, error) {
	_, v, err := s.newest(ctx, name)
	return v, err
}

func (s *Store) Put(ctx context.Context, name string, sealed []byte) error {
	return s.write(ctx, name, sealed, false)
}

func (s *Store) Delete(ctx context.Context, name string) error {
	return s.write(ctx, name, nil, true)
}

// write adds an entry, then prunes those older than it.
func (s *Store) write(ctx context.Context, name string, v []byte, deleted bool) error {
	e, err := s.newEntry(name, deleted)
	if err != nil {
		return err
	}
	if err := s.db.Put(ctx, e.key, v); err != nil {
		return err
	}
	return s.prune(ctx, name, e)
}

// prune deletes a secret's entries older than e.
func (s *Store) prune(ctx context.Context, name string, e entry) error {
	all, err := s.entries(ctx, name)
	if err != nil {
		return err
	}
	var failures []error
	for _, old := range all {
		if e.after(old) {
			failures = append(failures, s.db.Delete(ctx, old.key))
		}
	}
	return errors.Join(failures...)
}

func (s *Store) Replace(ctx context.Context, name string, old, sealed []byte) error {
	e, v, err := s.newest(ctx, name)
	if errors.Is(err, secrets.ErrNotFound) {
		return secrets.ErrChanged
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(v, old) {
		return secrets.ErrChanged
	}
	return s.db.Put(ctx, e.key, sealed)
}

// List is the names below prefix with a value: their newest entry not a delete.
func (s *Store) List(ctx context.Context, prefix string) ([]string, error) {
	keys, err := s.db.List(ctx, "/"+prefix)
	if err != nil {
		return nil, err
	}
	newest := map[string]entry{}
	for _, k := range keys {
		i := strings.LastIndex(k, "/")
		if i < 1 {
			continue
		}
		name := k[1:i]
		e, ok := parseEntry("/"+name+"/", k)
		if !ok {
			continue
		}
		if have, seen := newest[name]; !seen || e.after(have) {
			newest[name] = e
		}
	}
	out := make([]string, 0, len(newest))
	for name, e := range newest {
		if !e.deleted {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}
