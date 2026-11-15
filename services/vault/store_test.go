package vault

import (
	"context"
	"errors"
	"testing"
	"time"

	logging "github.com/ipfs/go-log/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/p2p/peer/peertest"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/secrets"
)

// store tests run over a real replicated database on one node.
func testStore(t *testing.T, clock *tick) *store {
	t.Helper()
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	db, err := pkgkvdb.Open(p, "vault-store-test", pkgkvdb.WithLogger(logging.Logger("vault-store-test")))
	require.NoError(t, err)
	t.Cleanup(db.Close)
	return &store{db: db, now: clock.Now}
}

type tick struct{ at time.Time }

func (c *tick) Now() time.Time { c.at = c.at.Add(time.Millisecond); return c.at }

func TestTheStoreKeepsTheNewestWriteAndReplaceNeverOverwritesANewerOne(t *testing.T) {
	s := testStore(t, &tick{at: time.Unix(1_700_000_000, 0)})
	ctx := t.Context()

	_, err := s.Get(ctx, "p/e/n")
	require.ErrorIs(t, err, secrets.ErrNotFound)
	require.ErrorIs(t, s.Replace(ctx, "p/e/n", nil, []byte("x")), secrets.ErrChanged)

	require.NoError(t, s.Put(ctx, "p/e/n", []byte("one")))
	require.NoError(t, s.Put(ctx, "p/e/n", []byte("two")))
	got, err := s.Get(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Equal(t, "two", string(got))
	all, err := s.entries(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Len(t, all, 1, "an older write was not pruned")

	// A rotation that read "two" while "three" was set rewrites only the entry it
	// read; "three" still wins.
	readEntry, read, err := s.newest(ctx, "p/e/n")
	require.NoError(t, err)
	require.NoError(t, s.Put(ctx, "p/e/n", []byte("three")))
	require.ErrorIs(t, s.Replace(ctx, "p/e/n", read, []byte("two, resealed")), secrets.ErrChanged)
	require.NoError(t, s.db.Put(ctx, readEntry.key, []byte("two, resealed")), "even a late rewrite of the entry it read")
	got, err = s.Get(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Equal(t, "three", string(got))

	require.NoError(t, s.Replace(ctx, "p/e/n", []byte("three"), []byte("three, resealed")))
	got, err = s.Get(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Equal(t, "three, resealed", string(got))

	require.NoError(t, s.Delete(ctx, "p/e/n"))
	_, err = s.Get(ctx, "p/e/n")
	require.ErrorIs(t, err, secrets.ErrNotFound)
	require.NoError(t, s.Put(ctx, "p/e/n", []byte("back")))
	got, err = s.Get(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Equal(t, "back", string(got), "a set after a delete was lost to it")

	require.NoError(t, s.Put(ctx, "p/e/m", []byte("m")))
	require.NoError(t, s.Put(ctx, "p/f/x", []byte("x")))
	require.NoError(t, s.Delete(ctx, "p/e/gone"))
	require.NoError(t, s.db.Put(ctx, "/p/e/stray", []byte("not an entry")))
	names, err := s.List(ctx, "p/e/")
	require.NoError(t, err)
	assert.Equal(t, []string{"p/e/m", "p/e/n"}, names)
}

func TestAnEntryKeyIsReadOnlyWhenItIsOne(t *testing.T) {
	for _, k := range []string{"/n/x", "/n/00000000000000000001", "/n/0000000000000000000a-id", "/n/00000000000000000001-", "/n/a/00000000000000000001-id", "/m/00000000000000000001-id"} {
		_, ok := parseEntry("/n/", k)
		assert.False(t, ok, k)
	}
	e, ok := parseEntry("/n/", "/n/00000000000000000002-ab-deleted")
	require.True(t, ok)
	assert.True(t, e.deleted)
	assert.Equal(t, "ab", e.id)
	assert.True(t, e.after(entry{writtenAt: 1}))
	assert.True(t, e.after(entry{writtenAt: 2, id: "aa"}))

	_, ok = secretOfEntry("p/e/n")
	assert.False(t, ok)
	_, ok = secretOfEntry("/p/e/n/x")
	assert.False(t, ok)
	_, ok = secretOfEntry("00000000000000000001-ab")
	assert.False(t, ok, "an entry of no secret")
	for _, key := range []string{"/p/e/n/00000000000000000001-ab", "p/e/n/00000000000000000001-ab"} {
		name, ok := secretOfEntry(key)
		require.True(t, ok, key)
		assert.Equal(t, "p/e/n", name, "an observer hears keys without the slash a listing carries")
	}
}

// failing is a database failing every read and write.
type failing struct{ kvdb.Instance }

func (failing) Get(context.Context, string) ([]byte, error)    { return nil, errFailing }
func (failing) Put(context.Context, string, []byte) error      { return errFailing }
func (failing) Delete(context.Context, string) error           { return errFailing }
func (failing) List(context.Context, string) ([]string, error) { return nil, errFailing }

var errFailing = errors.New("the database is failing")

// listing lists one entry it then fails to read or write.
type listing struct{ failing }

func (listing) List(_ context.Context, prefix string) ([]string, error) {
	return []string{prefix + "00000000000000000001-ab"}, nil
}

func TestAStoreWhoseDatabaseFailsSaysSo(t *testing.T) {
	ctx := t.Context()
	for _, db := range []kvdb.Instance{failing{}, listing{}} {
		s := newStore(db)
		_, err := s.Get(ctx, "p/e/n")
		assert.ErrorIs(t, err, errFailing)
		assert.ErrorIs(t, s.Put(ctx, "p/e/n", []byte("v")), errFailing)
		assert.ErrorIs(t, s.Delete(ctx, "p/e/n"), errFailing)
		assert.ErrorIs(t, s.Replace(ctx, "p/e/n", nil, []byte("v")), errFailing)
	}
	_, err := newStore(failing{}).List(ctx, "p/")
	assert.ErrorIs(t, err, errFailing)
}
