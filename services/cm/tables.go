package cm

import (
	"context"
	"errors"

	"github.com/samyfodil/musql/boost"
)

// The database's tables: an issuance is a row of certificates, kept after its key,
// a row of sealed among cm's other secrets; a project's standing on a zone a row of
// proofs. A sealed secret is the keyring's sealed message, one column per field.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS certificates (name TEXT NOT NULL, secret TEXT NOT NULL, not_after INTEGER NOT NULL, chain TEXT NOT NULL, project TEXT NOT NULL, zone TEXT NOT NULL, kept_at INTEGER NOT NULL, PRIMARY KEY (name, secret))`,
	`CREATE TABLE IF NOT EXISTS proofs (zone TEXT NOT NULL, project TEXT NOT NULL, outcome TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (zone, project))`,
	`CREATE TABLE IF NOT EXISTS sealed (name TEXT NOT NULL PRIMARY KEY, owner TEXT NOT NULL, key TEXT NOT NULL, version INTEGER NOT NULL, ring TEXT NOT NULL, nonce BLOB, ciphertext BLOB, genesis_r BLOB, genesis_key BLOB)`,
}

// The keys a commit names, which readers' answers are bound to: one issuance, and
// every issuance of a name.
func certificatesOf(name string) string         { return "certificates/" + name + "/" }
func certificateKey(name, secret string) string { return certificatesOf(name) + secret }

// errNotLeader is a write asked of a node that does not lead cm's database.
var errNotLeader = errors.New("cm: this node does not lead cm's database")

// ready reports whether the tables exist yet. Before the first write made them,
// every read is of nothing.
func (s *Store) ready(ctx context.Context) (bool, error) {
	if s.made.Load() {
		return true, nil
	}
	var n int
	if err := s.db.Reads().QueryRow(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'sealed'`).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		s.made.Store(true)
	}
	return n > 0, nil
}

// commit runs fn in one commit naming what fn says it changed, the tables made
// first when they are not yet. Only the node leading the database writes it.
func (s *Store) commit(ctx context.Context, fn func(tx *boost.Tx) ([]string, error)) error {
	if !s.group.IsLeader() {
		return errNotLeader
	}
	ok, err := s.ready(ctx)
	if err != nil {
		return err
	}
	if !ok {
		if err := s.db.Write(ctx, func(tx *boost.Tx) ([]string, error) {
			for _, stmt := range schema {
				if _, err := tx.Exec(ctx, stmt); err != nil {
					return nil, err
				}
			}
			return nil, nil
		}); err != nil {
			return err
		}
		s.made.Store(true)
	}
	return s.db.Write(ctx, fn)
}
