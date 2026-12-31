package registry

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"time"

	"github.com/samyfodil/musql/boost"

	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/services/registry/client"
)

// The index's tables. An artifact is a row in artifacts, under what names it; a node
// holding every block of a root is a row in held. Two artifacts may name one root,
// as two environments building the same bytes do, and it is held once. A root no
// artifact names is held by nobody once each holder has let it go.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS artifacts (project TEXT NOT NULL, environment TEXT NOT NULL, resource TEXT NOT NULL, commit_id TEXT NOT NULL, cid TEXT NOT NULL, size INTEGER NOT NULL, kept_ms INTEGER NOT NULL, PRIMARY KEY (project, environment, resource, commit_id))`,
	`CREATE INDEX IF NOT EXISTS artifacts_by_cid ON artifacts (cid)`,
	`CREATE TABLE IF NOT EXISTS held (cid TEXT NOT NULL, peer TEXT NOT NULL, PRIMARY KEY (cid, peer))`,
}

// changedKey is what every commit names: the index changed, which wakes each node's
// repair and each keep waiting on its holders.
const changedKey = "index"

// artifactKey is what a commit naming id's artifact names besides, and what a
// resolve of it is read from: a reader caching the answer is told when it changes,
// and not each time a holder does.
func artifactKey(id client.Identity) string {
	return "artifact/" + id.Project + "/" + id.Environment + "/" + id.Resource + "/" + id.Commit
}

// index is the registry's database as its handlers and its repair use it.
type index struct {
	db *raftsql.Database

	// made is set once the tables exist, which the first write makes on the leader
	// and the log brings to the others.
	made atomic.Bool
}

// ready reports whether the tables exist yet. Before the first write made them,
// every read is of nothing.
func (x *index) ready(ctx context.Context) (bool, error) {
	if x.made.Load() {
		return true, nil
	}
	var n int
	if err := x.db.Reads().QueryRow(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'held'`).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		x.made.Store(true)
	}
	return n > 0, nil
}

// commit runs fn in one commit naming changedKey and the keys fn names, the tables
// made first when they are not yet.
func (x *index) commit(ctx context.Context, fn func(tx *boost.Tx) ([]string, error)) error {
	ok, err := x.ready(ctx)
	if err != nil {
		return err
	}
	if !ok {
		if err := x.db.Write(ctx, func(tx *boost.Tx) ([]string, error) {
			for _, stmt := range schema {
				if _, err := tx.Exec(ctx, stmt); err != nil {
					return nil, err
				}
			}
			return nil, nil
		}); err != nil {
			return err
		}
		x.made.Store(true)
	}
	return x.db.Write(ctx, func(tx *boost.Tx) ([]string, error) {
		keys, err := fn(tx)
		if err != nil {
			return nil, err
		}
		return append([]string{changedKey}, keys...), nil
	})
}

// record names a as kept, in place of what its identity named before, and holder as
// holding its bytes, under what its environment may keep: the builds l drops are
// dropped in the same commit, and one that takes the environment past its size is
// not recorded at all.
func (x *index) record(ctx context.Context, a client.Artifact, holder string, l limits) error {
	return x.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		var kept string
		err := tx.QueryRow(ctx,
			`SELECT cid FROM artifacts WHERE project = ? AND environment = ? AND resource = ? AND commit_id = ?`,
			a.Project, a.Environment, a.Resource, a.Commit).Scan(&kept)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if kept == a.CID {
			// A KEEP SENT AGAIN finds its record: it keeps its time and its place
			// among its environment's builds, and only names one more holder.
			if _, err := tx.Exec(ctx, `INSERT OR IGNORE INTO held (cid, peer) VALUES (?, ?)`, a.CID, holder); err != nil {
				return nil, err
			}
			return []string{artifactKey(a.Identity)}, nil
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO artifacts (project, environment, resource, commit_id, cid, size, kept_ms) VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (project, environment, resource, commit_id) DO UPDATE SET cid = excluded.cid, size = excluded.size, kept_ms = excluded.kept_ms`,
			a.Project, a.Environment, a.Resource, a.Commit, a.CID, int64(a.Size), a.Kept.UnixMilli()); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT OR IGNORE INTO held (cid, peer) VALUES (?, ?)`, a.CID, holder); err != nil {
			return nil, err
		}
		dropped, err := l.prune(ctx, tx, a.Project, a.Environment, a.Identity)
		if err != nil {
			return nil, err
		}
		if err := l.within(ctx, tx, a); err != nil {
			return nil, err
		}
		return append(artifactKeys(dropped), artifactKey(a.Identity)), nil
	})
}

// prune drops the builds of an environment l no longer keeps, in a commit only when
// there are some: a commit wakes every node's repair.
func (x *index) prune(ctx context.Context, project, environment string, l limits) error {
	if ok, err := x.ready(ctx); err != nil || !ok {
		return err
	}
	doomed, err := l.doomed(ctx, x.db.Reads(), project, environment, client.Identity{})
	if err != nil || len(doomed) == 0 {
		return err
	}
	return x.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		dropped, err := l.prune(ctx, tx, project, environment, client.Identity{})
		return artifactKeys(dropped), err
	})
}

// artifactKeys is the key of each artifact ids names.
func artifactKeys(ids []client.Identity) []string {
	keys := make([]string, 0, len(ids)+1)
	for _, id := range ids {
		keys = append(keys, artifactKey(id))
	}
	return keys
}

// environment is one environment the index keeps builds of.
type environment struct{ project, environment string }

// environments is every environment the index keeps builds of.
func (x *index) environments(ctx context.Context) ([]environment, error) {
	if ok, err := x.ready(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := x.db.Reads().Query(ctx, `SELECT DISTINCT project, environment FROM artifacts ORDER BY project, environment`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []environment
	var e environment
	for rows.Next(&e.project, &e.environment) {
		out = append(out, e)
	}
	return out, rows.Err()
}

// hold marks holder as holding every block of root, or as no longer holding them.
func (x *index) hold(ctx context.Context, root, holder string, held bool) error {
	return x.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		if held {
			_, err := tx.Exec(ctx, `INSERT OR IGNORE INTO held (cid, peer) VALUES (?, ?)`, root, holder)
			return nil, err
		}
		_, err := tx.Exec(ctx, `DELETE FROM held WHERE cid = ? AND peer = ?`, root, holder)
		return nil, err
	})
}

// resolve is the artifact id names, client.ErrNotFound for one never kept.
func (x *index) resolve(ctx context.Context, id client.Identity) (client.Artifact, error) {
	if ok, err := x.ready(ctx); err != nil || !ok {
		return client.Artifact{}, errors.Join(err, client.ErrNotFound)
	}
	a := client.Artifact{Identity: id}
	var size, kept int64
	err := x.db.Reads().QueryRow(ctx, `SELECT cid, size, kept_ms FROM artifacts WHERE project = ? AND environment = ? AND resource = ? AND commit_id = ?`,
		id.Project, id.Environment, id.Resource, id.Commit).Scan(&a.CID, &size, &kept)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return client.Artifact{}, client.ErrNotFound
	case err != nil:
		return client.Artifact{}, err
	}
	a.Size, a.Kept = uint64(size), time.UnixMilli(kept)
	return a, nil
}

// names is whether an artifact the index keeps names root.
func (x *index) names(ctx context.Context, root string) (bool, error) {
	if ok, err := x.ready(ctx); err != nil || !ok {
		return false, err
	}
	var named bool
	err := x.db.Reads().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM artifacts WHERE cid = ?)`, root).Scan(&named)
	return named, err
}

// holders is every node the index says holds root.
func (x *index) holders(ctx context.Context, root string) ([]string, error) {
	if ok, err := x.ready(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := x.db.Reads().Query(ctx, `SELECT peer FROM held WHERE cid = ? ORDER BY peer`, root)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	var p string
	for rows.Next(&p) {
		out = append(out, p)
	}
	return out, rows.Err()
}

// rooted is one root the index knows of: whether an artifact names it, and who holds
// it.
type rooted struct {
	cid     string
	named   bool
	holders []string
}

// roots is every root an artifact names or a node holds, each with its holders.
func (x *index) roots(ctx context.Context) ([]rooted, error) {
	if ok, err := x.ready(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := x.db.Reads().Query(ctx,
		`SELECT r.cid, EXISTS (SELECT 1 FROM artifacts a WHERE a.cid = r.cid), coalesce(h.peer, '')
		 FROM (SELECT cid FROM artifacts UNION SELECT cid FROM held) r
		 LEFT JOIN held h ON h.cid = r.cid
		 ORDER BY r.cid, h.peer`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rooted
	var root, holder string
	var named bool
	for rows.Next(&root, &named, &holder) {
		if len(out) == 0 || out[len(out)-1].cid != root {
			out = append(out, rooted{cid: root, named: named})
		}
		if holder != "" {
			last := &out[len(out)-1]
			last.holders = append(last.holders, holder)
		}
	}
	return out, rows.Err()
}
