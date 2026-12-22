package auth

import (
	"context"
	"errors"
	"testing"

	logging "github.com/ipfs/go-log/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/p2p/peer/peertest"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// Auth's sealed secrets live in the database it already holds, apart from what else
// it keeps there: each write an entry of its own, a Replace never over a newer set.
func TestAuthsSealedSecretsStayApartInItsDatabase(t *testing.T) {
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	db, err := pkgkvdb.Open(p, "auth-sealed-test", pkgkvdb.WithLogger(logging.Logger("auth-sealed-test")))
	require.NoError(t, err)
	t.Cleanup(db.Close)
	ctx := t.Context()
	s := newSealed(db)
	require.NoError(t, db.Put(ctx, "/projects/QmShop", []byte("a project")))

	_, err = s.Get(ctx, "pepper/1")
	require.ErrorIs(t, err, keyring.ErrNotFound)
	require.ErrorIs(t, s.Replace(ctx, "pepper/1", nil, []byte("x")), keyring.ErrChanged)
	require.NoError(t, s.Put(ctx, "pepper/1", []byte("one")))
	require.NoError(t, s.Put(ctx, "pepper/1", []byte("two")))
	got, err := s.Get(ctx, "pepper/1")
	require.NoError(t, err)
	assert.Equal(t, "two", string(got))
	require.ErrorIs(t, s.Replace(ctx, "pepper/1", []byte("one"), []byte("resealed")), keyring.ErrChanged, "a Replace over a newer set")
	require.NoError(t, s.Replace(ctx, "pepper/1", []byte("two"), []byte("two, resealed")))
	require.NoError(t, s.Put(ctx, "links/QmShop/abc", []byte("creds")))
	require.NoError(t, s.Delete(ctx, "links/QmShop/abc"))

	names, err := s.List(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"pepper/1"}, names, "a listing reached past auth's secrets, or kept a deleted one")
	project, err := db.Get(ctx, "/projects/QmShop")
	require.NoError(t, err)
	assert.Equal(t, "a project", string(project))

	broken := newSealed(failingDB{})
	_, err = broken.Get(ctx, "pepper/1")
	require.ErrorIs(t, err, errFailingDB)
	require.ErrorIs(t, broken.Put(ctx, "pepper/1", nil), errFailingDB)
	_, err = broken.List(ctx, "")
	require.ErrorIs(t, err, errFailingDB)
}

// failingDB is a database failing every read and write.
type failingDB struct{ kvdb.Instance }

var errFailingDB = errors.New("the database is failing")

func (failingDB) Get(context.Context, string) ([]byte, error)    { return nil, errFailingDB }
func (failingDB) Put(context.Context, string, []byte) error      { return errFailingDB }
func (failingDB) Delete(context.Context, string) error           { return errFailingDB }
func (failingDB) List(context.Context, string) ([]string, error) { return nil, errFailingDB }
