package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	ds "github.com/ipfs/go-datastore"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/pkg/proto/codec"
)

// store.go is what auth keeps in kvdb until its sign-in state is sealed and its
// keys move to a replicated cache (D101, D102): sessions, pending browser and
// device sign-ins, and each node's published key. Accounts are in auth's musql
// database (accounts.go). Every row is in its own prefix, and its value is one of
// authv2's *Row messages (store.proto).
const (
	prefixSessions = "/sessions/"
	prefixPending  = "/pending/"
	prefixDevice   = "/device/"
	prefixKeys     = "/keys/"
)

var ErrNotFound = errors.New("auth: not found")

// digest is a fixed-width, segment-safe stand-in for a value that is either
// secret (a token) or arbitrary (an issuer, a subject).
func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

type store struct{ db kvdb.Instance }

func (s store) put(ctx context.Context, key string, v codec.Record) error {
	b, err := v.MarshalVT()
	if err != nil {
		return fmt.Errorf("auth: encoding %s: %w", key, err)
	}
	if err := s.db.Put(ctx, key, b); err != nil {
		return fmt.Errorf("auth: writing %s: %w", key, err)
	}
	return nil
}

// get reads key into v, which must be empty; a missing row is ErrNotFound and
// anything else is an error, so "not there" and "could not look" stay apart.
func (s store) get(ctx context.Context, key string, v codec.Record) error {
	b, err := s.db.Get(ctx, key)
	switch {
	case errors.Is(err, ds.ErrNotFound):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("auth: reading %s: %w", key, err)
	}
	if err := codec.Decode(b, v); err != nil {
		return fmt.Errorf("auth: decoding %s: %w", key, err)
	}
	return nil
}

func (s store) del(ctx context.Context, key string) error {
	if err := s.db.Delete(ctx, key); err != nil && !errors.Is(err, ds.ErrNotFound) {
		return fmt.Errorf("auth: deleting %s: %w", key, err)
	}
	return nil
}
