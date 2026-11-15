// Package txn is auth's database as its tables are written: in transactions, the
// tables made by the first write. The database is musql in Leader mode, so a write
// runs on the node leading it, and a transaction that began before another commit
// landed is run again rather than failed. It is read and written through musql's
// boost, not database/sql.
package txn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/samyfodil/musql/boost"
	"github.com/samyfodil/musql/engine"
)

// DB is a database whose tables schema makes, marker among them.
type DB struct {
	*boost.DB
	schema []string
	marker string

	// made is set once the tables exist, which the first write makes on the leader
	// and the log brings to the others.
	made atomic.Bool
}

// New is db, its tables made by schema's statements, marker the name of one of
// them: present, it says they all are.
func New(db *sql.DB, marker string, schema ...string) (*DB, error) {
	b, err := boost.Wrap(db)
	if err != nil {
		return nil, err
	}
	return &DB{DB: b, schema: schema, marker: marker}, nil
}

// Made reports whether the tables exist yet. Before the first write made them,
// every read is of nothing.
func (d *DB) Made(ctx context.Context) (bool, error) {
	if d.made.Load() {
		return true, nil
	}
	var n int
	if err := d.QueryRow(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, d.marker).Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		d.made.Store(true)
	}
	return n > 0, nil
}

// Write runs fn in one transaction, the tables made first when they are not yet.
// Run on any node but the writer, it fails with replication.ErrNotWriter.
func (d *DB) Write(ctx context.Context, fn func(*boost.Tx) error) error {
	ok, err := d.Made(ctx)
	if err != nil {
		return err
	}
	if !ok {
		if err := d.tx(ctx, func(tx *boost.Tx) error {
			for _, stmt := range d.schema {
				if _, err := tx.Exec(ctx, stmt); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("txn: making the tables: %w", err)
		}
		d.made.Store(true)
	}
	return d.tx(ctx, fn)
}

// tx runs fn again while another commit lands during it, as SQLite's busy
// timeout would, until musql's.
func (d *DB) tx(ctx context.Context, fn func(*boost.Tx) error) error {
	deadline := time.Now().Add(engine.BusyTimeout)
	delay := time.Millisecond
	for {
		err := d.once(ctx, fn)
		if !errors.Is(err, engine.ErrBusy) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return err
		}
		delay = min(2*delay, 5*time.Millisecond)
	}
}

func (d *DB) once(ctx context.Context, fn func(*boost.Tx) error) error {
	tx, err := d.Begin(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}
