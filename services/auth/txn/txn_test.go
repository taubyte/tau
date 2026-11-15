package txn

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/samyfodil/musql/boost"

	"github.com/samyfodil/musql/driver"
	"github.com/samyfodil/musql/engine"
	"github.com/stretchr/testify/require"
)

const things = `CREATE TABLE IF NOT EXISTS things (id TEXT PRIMARY KEY, n INTEGER NOT NULL)`

func openRaw(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open(driver.DriverName, filepath.Join(t.TempDir(), "t.db"))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

func open(t *testing.T, schema ...string) *DB {
	t.Helper()
	d, err := New(openRaw(t), "things", schema...)
	require.NoError(t, err)
	return d
}

func insert(id string, n int) func(*boost.Tx) error {
	return func(tx *boost.Tx) error {
		_, err := tx.Exec(context.Background(), `INSERT INTO things (id, n) VALUES (?, ?)`, id, n)
		return err
	}
}

func count(t *testing.T, d *DB) int {
	t.Helper()
	var n int
	require.NoError(t, d.QueryRow(t.Context(), `SELECT count(*) FROM things`).Scan(&n))
	return n
}

func TestTheFirstWriteMakesTheTables(t *testing.T) {
	ctx := t.Context()
	d := open(t, things, `CREATE TABLE IF NOT EXISTS others (id TEXT PRIMARY KEY)`)
	made, err := d.Made(ctx)
	require.NoError(t, err)
	require.False(t, made)

	require.NoError(t, d.Write(ctx, insert("a", 1)))
	made, err = d.Made(ctx)
	require.NoError(t, err)
	require.True(t, made)
	require.Equal(t, 1, count(t, d))
	_, err = d.Exec(t.Context(), `INSERT INTO others (id) VALUES ('x')`)
	require.NoError(t, err)

	// A write that fails leaves nothing of itself.
	refused := errors.New("refused")
	err = d.Write(ctx, func(tx *boost.Tx) error {
		if err := insert("b", 2)(tx); err != nil {
			return err
		}
		return refused
	})
	require.ErrorIs(t, err, refused)
	require.Equal(t, 1, count(t, d))
}

// Made reads the tables once more until they are there, and never again after.
func TestAnotherWriterMakesTheTables(t *testing.T) {
	ctx := t.Context()
	raw := openRaw(t)
	d, err := New(raw, "things", things)
	require.NoError(t, err)
	other, err := New(raw, "things", things)
	require.NoError(t, err)
	made, err := other.Made(ctx)
	require.NoError(t, err)
	require.False(t, made)
	require.NoError(t, d.Write(ctx, insert("a", 1)))
	made, err = other.Made(ctx)
	require.NoError(t, err)
	require.True(t, made)
	require.True(t, other.made.Load())
}

func TestAWriteAnotherCommitOvertookRunsAgain(t *testing.T) {
	ctx := t.Context()
	d := open(t, things)
	require.NoError(t, d.Write(ctx, insert("a", 1)))

	runs := 0
	require.NoError(t, d.Write(ctx, func(tx *boost.Tx) error {
		runs++
		var n int
		if err := tx.QueryRow(t.Context(), `SELECT n FROM things WHERE id = 'a'`).Scan(&n); err != nil {
			return err
		}
		if runs == 1 {
			if _, err := d.Exec(t.Context(), `UPDATE things SET n = n + 10 WHERE id = 'a'`); err != nil {
				return err
			}
		}
		_, err := tx.Exec(t.Context(), `UPDATE things SET n = ? WHERE id = 'a'`, n+1)
		return err
	}))
	require.Equal(t, 2, runs)
	var n int
	require.NoError(t, d.QueryRow(t.Context(), `SELECT n FROM things WHERE id = 'a'`).Scan(&n))
	require.Equal(t, 12, n, "the second run read what overtook the first")
}

// A write overtaken again and again gives up once its caller does, well before
// the busy timeout.
func TestAnOvertakenWriteStopsWithItsCaller(t *testing.T) {
	d := open(t, things)
	require.NoError(t, d.Write(t.Context(), insert("a", 1)))
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := d.Write(ctx, func(tx *boost.Tx) error {
		var n int
		if err := tx.QueryRow(t.Context(), `SELECT n FROM things WHERE id = 'a'`).Scan(&n); err != nil {
			return err
		}
		if _, err := d.Exec(t.Context(), `UPDATE things SET n = n + 1 WHERE id = 'a'`); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `UPDATE things SET n = ? WHERE id = 'a'`, n)
		return err
	})
	require.Error(t, err)
	require.Less(t, time.Since(start), engine.BusyTimeout)
}

func TestTablesThatCannotBeMadeAreAnError(t *testing.T) {
	ctx := t.Context()
	d := open(t, `CREATE TABLE things (`)
	require.ErrorContains(t, d.Write(ctx, insert("a", 1)), "txn: making the tables")

	raw := openRaw(t)
	d, err := New(raw, "things", things)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	require.Error(t, d.Write(ctx, insert("a", 1)))
	_, err = d.Made(ctx)
	require.Error(t, err)
}

func TestAClosedDatabaseIsRefused(t *testing.T) {
	raw := openRaw(t)
	require.NoError(t, raw.Close())
	_, err := New(raw, "things", things)
	require.Error(t, err)
}
