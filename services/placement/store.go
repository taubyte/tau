package placement

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/samyfodil/musql/boost"

	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raftsql"
)

// The database's tables. A service's report is a row in reports, what it holds a
// row per placement in placements, and when it last reported a row in seen. No
// reader caches seen, nor a report's handling, which moves at every report.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS reports (peer TEXT NOT NULL, service TEXT NOT NULL, room REAL NOT NULL, handling INTEGER NOT NULL, addresses TEXT NOT NULL, PRIMARY KEY (peer, service))`,
	`CREATE TABLE IF NOT EXISTS placements (service TEXT NOT NULL, resource TEXT NOT NULL, peer TEXT NOT NULL, protocol TEXT NOT NULL, transport TEXT NOT NULL, port INTEGER NOT NULL, PRIMARY KEY (service, resource, peer, protocol, transport))`,
	`CREATE TABLE IF NOT EXISTS seen (peer TEXT NOT NULL, service TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (peer, service))`,
	`CREATE TABLE IF NOT EXISTS granted (service TEXT NOT NULL, resource TEXT NOT NULL, peer TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (service, resource, peer))`,
}

// roomStep is the least change of a service's room a report writes: a figure that
// moves a little at every report would tell every reader of that service's advice
// at every report.
const roomStep = 0.05

// The keys a commit names, which readers' answers are bound to: a service's room
// and addresses, and who holds one resource.
func reportKey(service, peer string) string        { return "reports/" + service + "/" + peer }
func reportsOf(service string) string              { return "reports/" + service + "/" }
func placementKey(service, resource string) string { return "placements/" + service + "/" + resource }

// placed is one thing a service holds; a proxy's socket carries where a client
// connects. Its identity is the resource, the protocol and the transport: one proxy
// can hold a postgres socket and an https one on one name.
type placed struct {
	resource, protocol, transport string
	port                          int
}

func (p placed) same(o placed) bool {
	return p.resource == o.resource && p.protocol == o.protocol && p.transport == o.transport
}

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

// report is one service's report.
type report struct {
	peer, service string
	room          float64
	handling      uint64
	addresses     []string
	placements    []placed
}

// keep writes a report, naming what it changed: its room by a step or more, its
// addresses, or its handling into another of the policy's bands.
func (s *store) keep(ctx context.Context, r report, pol policy) error {
	addresses := strings.Join(r.addresses, "\n")
	return s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		var changed []string
		var room float64
		var handling int64
		var had string
		err := tx.QueryRow(ctx, `SELECT room, handling, addresses FROM reports WHERE peer = ? AND service = ?`, r.peer, r.service).Scan(&room, &handling, &had)
		switch {
		case errors.Is(err, sql.ErrNoRows) || err == nil && (math.Abs(room-r.room) >= roomStep || had != addresses || pol.band(uint64(handling)) != pol.band(r.handling)):
			if _, err := tx.Exec(ctx, `INSERT INTO reports (peer, service, room, handling, addresses) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT (peer, service) DO UPDATE SET room = excluded.room, handling = excluded.handling, addresses = excluded.addresses`,
				r.peer, r.service, r.room, int64(r.handling), addresses); err != nil {
				return nil, err
			}
			changed = append(changed, reportKey(r.service, r.peer))
		case err != nil:
			return nil, err
		default:
			if _, err := tx.Exec(ctx, `UPDATE reports SET handling = ? WHERE peer = ? AND service = ?`, int64(r.handling), r.peer, r.service); err != nil {
				return nil, err
			}
		}
		held, err := heldBy(ctx, tx, r.peer, r.service)
		if err != nil {
			return nil, err
		}
		cutoff := s.now().Add(-pol.stale).UnixNano()
		for _, p := range r.placements {
			i := slices.IndexFunc(held, p.same)
			switch {
			case i < 0:
				if _, err := tx.Exec(ctx, `INSERT INTO placements (service, resource, peer, protocol, transport, port) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
					r.service, p.resource, r.peer, p.protocol, p.transport, p.port); err != nil {
					return nil, err
				}
			case held[i].port != p.port:
				if _, err := tx.Exec(ctx, `UPDATE placements SET port = ? WHERE service = ? AND resource = ? AND peer = ? AND protocol = ? AND transport = ?`,
					p.port, r.service, p.resource, r.peer, p.protocol, p.transport); err != nil {
					return nil, err
				}
			default:
				continue
			}
			changed = append(changed, placementKey(r.service, p.resource))
		}
		for _, h := range held {
			if slices.ContainsFunc(r.placements, h.same) {
				continue
			}
			// A GRANT STANDS FOR AS LONG AS A REPORT MAY BE LATE: one read before the node
			// was granted, or before it started what it was granted, is no word on it.
			var fresh int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM granted WHERE service = ? AND resource = ? AND peer = ? AND at > ?`,
				r.service, h.resource, r.peer, cutoff).Scan(&fresh); err != nil {
				return nil, err
			}
			if fresh > 0 {
				continue
			}
			if _, err := tx.Exec(ctx, `DELETE FROM placements WHERE service = ? AND resource = ? AND peer = ? AND protocol = ? AND transport = ?`,
				r.service, h.resource, r.peer, h.protocol, h.transport); err != nil {
				return nil, err
			}
			changed = append(changed, placementKey(r.service, h.resource))
		}
		if _, err := tx.Exec(ctx, `DELETE FROM granted WHERE peer = ? AND service = ? AND at <= ?`, r.peer, r.service, cutoff); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO seen (peer, service, at) VALUES (?, ?, ?) ON CONFLICT (peer, service) DO UPDATE SET at = excluded.at`, r.peer, r.service, s.now().UnixNano()); err != nil {
			return nil, err
		}
		return changed, nil
	})
}

func heldBy(ctx context.Context, tx *boost.Tx, peer, service string) ([]placed, error) {
	rows, err := tx.Query(ctx, `SELECT resource, protocol, transport, port FROM placements WHERE peer = ? AND service = ? ORDER BY resource, protocol, transport`, peer, service)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []placed
	var p placed
	for rows.Next(&p.resource, &p.protocol, &p.transport, &p.port) {
		out = append(out, p)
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
		for _, p := range held {
			changed = append(changed, placementKey(service, p.resource))
		}
		for _, stmt := range []string{
			`DELETE FROM placements WHERE peer = ? AND service = ?`,
			`DELETE FROM granted WHERE peer = ? AND service = ?`,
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

// candidate is a node that can serve a resource; one holding it on a socket says
// where.
type candidate struct {
	peer      string
	holds     bool
	room      float64
	handling  uint64
	addresses []string
	placed
}

// grant records peer as holding service's resource when fewer than most other
// nodes do, counted and written in one commit, so two nodes asking at once cannot
// both pass the ceiling. It stands for the policy's stale; after that the node's
// reports keep or drop it.
func (s *store) grant(ctx context.Context, peer, service, resource string, most int) (bool, error) {
	var granted bool
	err := s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		granted = false
		var others int
		if err := tx.QueryRow(ctx, `SELECT count(DISTINCT peer) FROM placements WHERE service = ? AND resource = ? AND peer != ?`,
			service, resource, peer).Scan(&others); err != nil {
			return nil, err
		}
		if others >= most {
			return nil, nil
		}
		granted = true
		if _, err := tx.Exec(ctx, `INSERT INTO placements (service, resource, peer, protocol, transport, port) VALUES (?, ?, ?, '', '', 0) ON CONFLICT DO NOTHING`,
			service, resource, peer); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO granted (service, resource, peer, at) VALUES (?, ?, ?, ?) ON CONFLICT DO UPDATE SET at = excluded.at`,
			service, resource, peer, s.now().UnixNano()); err != nil {
			return nil, err
		}
		return []string{placementKey(service, resource)}, nil
	})
	return granted, err
}

// advise is resource's candidates among service's nodes: every one holding it
// first, each socket of it, a workload's pair ahead of the rest (policy.paired), then
// the others, each by room, then by what they are handling, up to n nodes and always
// one that does not hold it when there is one, to grow onto; d is what the answer was
// read from.
func (s *store) advise(ctx context.Context, service, resource string, n int, pol policy, d *protocolcache.Depends) ([]candidate, error) {
	d.Read(placementKey(service, resource))
	d.Listed(reportsOf(service))
	if ok, err := s.ready(ctx); err != nil || !ok {
		return nil, err
	}
	db := s.db.Reads()
	var out []candidate
	rows, err := db.Query(ctx, `SELECT p.peer, p.protocol, p.transport, p.port, r.room, r.handling, r.addresses
		FROM placements p JOIN reports r ON r.peer = p.peer AND r.service = p.service
		WHERE p.service = ? AND p.resource = ? ORDER BY r.room DESC, r.handling, p.peer, p.protocol, p.transport`, service, resource)
	if err != nil {
		return nil, err
	}
	var c candidate
	var handling int64
	var addresses string
	held := map[string]bool{}
	for rows.Next(&c.peer, &c.protocol, &c.transport, &c.port, &c.room, &handling, &addresses) {
		c.holds, c.resource, c.handling, c.addresses = true, resource, uint64(handling), split(addresses)
		out = append(out, c)
		held[c.peer] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	pol.paired(resource, out)
	nodes := len(held)
	n = max(n, nodes+1)
	rows, err = db.Query(ctx, `SELECT peer, room, handling, addresses FROM reports WHERE service = ? ORDER BY room DESC, handling, peer`, service)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for nodes < n {
		c = candidate{}
		if !rows.Next(&c.peer, &c.room, &handling, &addresses) {
			break
		}
		if held[c.peer] {
			continue
		}
		c.handling, c.addresses = uint64(handling), split(addresses)
		out = append(out, c)
		nodes++
	}
	return out, rows.Err()
}

// crowd is a resource held on more than one node, its holders in advise's order.
type crowd struct {
	service, resource string
	holders           []string
}

// crowded is every resource a service holds on more than one node, with the holders
// that reported ranked as advise ranks them: by room, then by what they are
// handling, then by peer.
func (s *store) crowded(ctx context.Context) ([]crowd, error) {
	if ok, err := s.ready(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.db.Reads().Query(ctx, `SELECT p.service, p.resource, p.peer
		FROM placements p JOIN reports r ON r.peer = p.peer AND r.service = p.service
		JOIN (SELECT service, resource FROM placements GROUP BY service, resource HAVING count(DISTINCT peer) > 1) c
			ON c.service = p.service AND c.resource = p.resource
		ORDER BY p.service, p.resource, r.room DESC, r.handling, p.peer`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []crowd
	var service, resource, peer string
	for rows.Next(&service, &resource, &peer) {
		if n := len(out); n == 0 || out[n-1].service != service || out[n-1].resource != resource {
			out = append(out, crowd{service: service, resource: resource})
		}
		last := &out[len(out)-1]
		if !slices.Contains(last.holders, peer) {
			last.holders = append(last.holders, peer)
		}
	}
	return out, rows.Err()
}

func split(addresses string) []string {
	if addresses == "" {
		return nil
	}
	return strings.Split(addresses, "\n")
}

// sight is what a service last reported of itself.
type sight struct {
	room      float64
	handling  uint64
	addresses []string
}

// sightOf is a service's last report; ok is false when it never reported.
func (s *store) sightOf(ctx context.Context, peer, service string) (sight, bool, error) {
	if ok, err := s.ready(ctx); err != nil || !ok {
		return sight{}, false, err
	}
	var out sight
	var handling int64
	var addresses string
	err := s.db.Reads().QueryRow(ctx, `SELECT room, handling, addresses FROM reports WHERE peer = ? AND service = ?`, peer, service).Scan(&out.room, &handling, &addresses)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return sight{}, false, nil
	case err != nil:
		return sight{}, false, err
	}
	out.handling, out.addresses = uint64(handling), split(addresses)
	return out, true, nil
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
