package cm

import (
	"context"
	"errors"
	"strings"

	"github.com/samyfodil/musql/boost"
)

// table is one of the database's tables: its name and its columns.
type table struct{ name, columns string }

// The database's tables: an issuance of one of the cloud's names is a row of named,
// and of a project's certificate a row of held, each kept after its key, a row of
// sealed among cm's other secrets; a project's standing on a zone a row of proofs; a
// deployment's generated label a row of generated, and a proxy's SRV id a row of
// srv. A sealed secret is the keyring's sealed message, one column per field.
var schema = []table{
	{"named", `name TEXT NOT NULL, secret TEXT NOT NULL, not_after INTEGER NOT NULL, chain TEXT NOT NULL, kept_at INTEGER NOT NULL, PRIMARY KEY (name, secret)`},
	{"held", `project TEXT NOT NULL, certificate TEXT NOT NULL, secret TEXT NOT NULL, provided INTEGER NOT NULL, not_after INTEGER NOT NULL, chain TEXT NOT NULL, kept_at INTEGER NOT NULL, PRIMARY KEY (project, certificate, secret)`},
	{"proofs", `zone TEXT NOT NULL, project TEXT NOT NULL, outcome TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (zone, project)`},
	{"sealed", `name TEXT NOT NULL PRIMARY KEY, owner TEXT NOT NULL, key TEXT NOT NULL, version INTEGER NOT NULL, copy TEXT NOT NULL, ring TEXT NOT NULL, nonce BLOB, ciphertext BLOB, genesis_r BLOB, genesis_key BLOB`},
	generatedLabels.schema(),
	srvIDs.schema(),
}

func (t table) create() string {
	return "CREATE TABLE IF NOT EXISTS " + t.name + " (" + t.columns + ")"
}

// madeQuery counts the tables of schema that exist.
var madeQuery = `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name IN (?` + strings.Repeat(", ?", len(schema)-1) + `)`

// The keys a commit names, which readers' answers are bound to: one issuance, and
// every issuance of a name or of a project's certificate.
func certificatesOf(name string) string         { return "certificates/" + name + "/" }
func certificateKey(name, secret string) string { return certificatesOf(name) + secret }
func heldOf(project, id string) string          { return "held/" + project + "/" + id + "/" }
func heldKey(project, id, secret string) string { return heldOf(project, id) + secret }

// errNotLeader is a write asked of a node that does not lead cm's database.
var errNotLeader = errors.New("cm: this node does not lead cm's database")

// ready reports whether every table exists yet. Before the first write made them,
// every read is of nothing; a database made before a table was added gains it on the
// next write.
func (s *Store) ready(ctx context.Context) (bool, error) {
	if s.made.Load() {
		return true, nil
	}
	names := make([]any, len(schema))
	for i, t := range schema {
		names[i] = t.name
	}
	var n int
	if err := s.db.Reads().QueryRow(ctx, madeQuery, names...).Scan(&n); err != nil {
		return false, err
	}
	made := n == len(schema)
	if made {
		s.made.Store(true)
	}
	return made, nil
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
			for _, t := range schema {
				if _, err := tx.Exec(ctx, t.create()); err != nil {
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
