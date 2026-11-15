package placement

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"github.com/samyfodil/musql/boost"

	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raftsql"
)

// The database's tables. A service's report is a row in reports, what it holds a
// row per resource in placements, and when it last reported a row in seen, which no
// reader caches, so a report that changes nothing else names no key.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS reports (peer TEXT NOT NULL, service TEXT NOT NULL, room REAL NOT NULL, PRIMARY KEY (peer, service))`,
	`CREATE TABLE IF NOT EXISTS placements (service TEXT NOT NULL, resource TEXT NOT NULL, peer TEXT NOT NULL, PRIMARY KEY (service, resource, peer))`,
	`CREATE TABLE IF NOT EXISTS seen (peer TEXT NOT NULL, service TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (peer, service))`,
}

// roomStep is the least change of a service's room a report writes: a figure that
// moves a little at every report would tell every reader of that service's advice
// at every report.
const roomStep = 0.05

// The keys a commit names, which readers' answers are bound to: a service's room,
// and who holds one resource.
func reportKey(service, peer string) string        { return "reports/" + service + "/" + peer }
func reportsOf(service string) string              { return "reports/" + service + "/" }
func placementKey(service, resource string) string { return "placements/" + service + "/" + resource }

// store is placement's database as the collector, query and the garbage collector
// use it.
type store struct {
	db  *raftsql.Database
	now func() time.Time

	// made is set once the tables exist, which the first write makes on the leader
	// and the log brings to the others.
	made atomic.Bool
}

// ready reports whether the tables exist yet. Before the first write made them,
// every read is of nothing.
func (s *store) ready(ctx context.Context) (bool, error) {
	if s.made.Load() {
		return true, nil
	}
	var n int
	if err := s.db.Reads().QueryRow(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'seen'`).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		s.made.Store(true)
	}
	return n > 0, nil
}

// commit runs fn in one commit naming what fn says it changed, the tables made
// first when they are not yet.
func (s *store) commit(ctx context.Context, fn func(tx *boost.Tx) ([]string, error)) error {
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

// report is one service's report: its room and everything it holds.
type report struct {
	peer, service string
	room          float64
	placements    []string
}

// keep writes a report, naming what it changed.
func (s *store) keep(ctx context.Context, r report) error {
	return s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		var changed []string
		var room float64
		err := tx.QueryRow(ctx, `SELECT room FROM reports WHERE peer = ? AND service = ?`, r.peer, r.service).Scan(&room)
		switch {
		case errors.Is(err, sql.ErrNoRows) || err == nil && math.Abs(room-r.room) >= roomStep:
			if _, err := tx.Exec(ctx, `INSERT INTO reports (peer, service, room) VALUES (?, ?, ?) ON CONFLICT (peer, service) DO UPDATE SET room = excluded.room`, r.peer, r.service, r.room); err != nil {
				return nil, err
			}
			changed = append(changed, reportKey(r.service, r.peer))
		case err != nil:
			return nil, err
		}
		held, err := heldBy(ctx, tx, r.peer, r.service)
		if err != nil {
			return nil, err
		}
		for _, resource := range r.placements {
			if slices.Contains(held, resource) {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO placements (service, resource, peer) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, r.service, resource, r.peer); err != nil {
				return nil, err
			}
			changed = append(changed, placementKey(r.service, resource))
		}
		for _, resource := range held {
			if slices.Contains(r.placements, resource) {
				continue
			}
			if _, err := tx.Exec(ctx, `DELETE FROM placements WHERE service = ? AND resource = ? AND peer = ?`, r.service, resource, r.peer); err != nil {
				return nil, err
			}
			changed = append(changed, placementKey(r.service, resource))
		}
		if _, err := tx.Exec(ctx, `INSERT INTO seen (peer, service, at) VALUES (?, ?, ?) ON CONFLICT (peer, service) DO UPDATE SET at = excluded.at`, r.peer, r.service, s.now().UnixNano()); err != nil {
			return nil, err
		}
		return changed, nil
	})
}

func heldBy(ctx context.Context, tx *boost.Tx, peer, service string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT resource FROM placements WHERE peer = ? AND service = ? ORDER BY resource`, peer, service)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	var resource string
	for rows.Next(&resource) {
		out = append(out, resource)
	}
	return out, rows.Err()
}

// seen marks a service as heard from now, changing nothing a reader caches.
func (s *store) seen(ctx context.Context, peer, service string) error {
	return s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		_, err := tx.Exec(ctx, `UPDATE seen SET at = ? WHERE peer = ? AND service = ?`, s.now().UnixNano(), peer, service)
		return nil, err
	})
}

// forget removes everything a service reported, naming it.
func (s *store) forget(ctx context.Context, peer, service string) error {
	return s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		held, err := heldBy(ctx, tx, peer, service)
		if err != nil {
			return nil, err
		}
		changed := []string{reportKey(service, peer)}
		for _, resource := range held {
			changed = append(changed, placementKey(service, resource))
		}
		for _, stmt := range []string{
			`DELETE FROM placements WHERE peer = ? AND service = ?`,
			`DELETE FROM reports WHERE peer = ? AND service = ?`,
			`DELETE FROM seen WHERE peer = ? AND service = ?`,
		} {
			if _, err := tx.Exec(ctx, stmt, peer, service); err != nil {
				return nil, err
			}
		}
		return changed, nil
	})
}

// candidate is a node that can serve a resource.
type candidate struct {
	peer  string
	holds bool
	room  float64
}

// advise is resource's candidates among service's nodes: those holding it first,
// then the others, each by room, at most n; d is what the answer was read from.
func (s *store) advise(ctx context.Context, service, resource string, n int, d *protocolcache.Depends) ([]candidate, error) {
	d.Read(placementKey(service, resource))
	d.Listed(reportsOf(service))
	if ok, err := s.ready(ctx); err != nil || !ok {
		return nil, err
	}
	db := s.db.Reads()
	var out []candidate
	rows, err := db.Query(ctx, `SELECT p.peer, r.room FROM placements p JOIN reports r ON r.peer = p.peer AND r.service = p.service
		WHERE p.service = ? AND p.resource = ? ORDER BY r.room DESC, p.peer`, service, resource)
	if err != nil {
		return nil, err
	}
	c := candidate{holds: true}
	for len(out) < n && rows.Next(&c.peer, &c.room) {
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) >= n {
		return out, err
	}
	rows, err = db.Query(ctx, `SELECT peer, room FROM reports WHERE service = ? ORDER BY room DESC, peer`, service)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	c = candidate{}
	for len(out) < n && rows.Next(&c.peer, &c.room) {
		if !slices.ContainsFunc(out, func(o candidate) bool { return o.peer == c.peer }) {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

// roomOf is a service's last reported room; ok is false when it never reported.
func (s *store) roomOf(ctx context.Context, peer, service string) (float64, bool, error) {
	if ok, err := s.ready(ctx); err != nil || !ok {
		return 0, false, err
	}
	var room float64
	err := s.db.Reads().QueryRow(ctx, `SELECT room FROM reports WHERE peer = ? AND service = ?`, peer, service).Scan(&room)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, err
	}
	return room, true, nil
}

// heard is a service and when it last reported.
type heard struct {
	peer, service string
	at            time.Time
}

// staleSince is every service that last reported before t.
func (s *store) staleSince(ctx context.Context, t time.Time) ([]heard, error) {
	if ok, err := s.ready(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.db.Reads().Query(ctx, `SELECT peer, service, at FROM seen WHERE at < ? ORDER BY peer, service`, t.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []heard
	var h heard
	var at int64
	for rows.Next(&h.peer, &h.service, &at) {
		h.at = time.Unix(0, at)
		out = append(out, h)
	}
	return out, rows.Err()
}
