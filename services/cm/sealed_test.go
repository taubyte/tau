package cm

import (
	"testing"

	logging "github.com/ipfs/go-log/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/secrets"
)

// cm's sealed secrets live in its database, apart from the issuances it keeps there:
// each write an entry of its own, a Replace never over a newer set.
func TestCmsSealedSecretsStayApartInItsDatabase(t *testing.T) {
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	db, err := pkgkvdb.Open(p, "cm-sealed-test", pkgkvdb.WithLogger(logging.Logger("cm-sealed-test")))
	require.NoError(t, err)
	t.Cleanup(db.Close)
	ctx := t.Context()
	s := newSealed(db)
	require.NoError(t, db.Put(ctx, "/cert/a.tau.example/1/x", []byte("an issuance")))

	_, err = s.Get(ctx, "leaf-1")
	require.ErrorIs(t, err, secrets.ErrNotFound)
	require.ErrorIs(t, s.Replace(ctx, "leaf-1", nil, []byte("x")), secrets.ErrChanged)
	require.NoError(t, s.Put(ctx, "leaf-1", []byte("one")))
	require.NoError(t, s.Put(ctx, "leaf-1", []byte("two")))
	got, err := s.Get(ctx, "leaf-1")
	require.NoError(t, err)
	assert.Equal(t, "two", string(got))
	require.ErrorIs(t, s.Replace(ctx, "leaf-1", []byte("one"), []byte("resealed")), secrets.ErrChanged, "a Replace over a newer set")
	require.NoError(t, s.Replace(ctx, "leaf-1", []byte("two"), []byte("two, resealed")))
	got, err = s.Get(ctx, "leaf-1")
	require.NoError(t, err)
	assert.Equal(t, "two, resealed", string(got))
	require.NoError(t, s.Put(ctx, "domain-key/1", []byte("k")))
	require.NoError(t, s.Delete(ctx, "domain-key/1"))
	_, err = s.Get(ctx, "domain-key/1")
	require.ErrorIs(t, err, secrets.ErrNotFound)

	names, err := s.List(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"leaf-1"}, names, "a listing reached past cm's secrets, or kept a deleted one")
	issuance, err := db.Get(ctx, "/cert/a.tau.example/1/x")
	require.NoError(t, err)
	assert.Equal(t, "an issuance", string(issuance))

	broken := newSealed(failingDB{})
	_, err = broken.Get(ctx, "leaf-1")
	require.ErrorIs(t, err, errDown)
	require.ErrorIs(t, broken.Put(ctx, "leaf-1", nil), errDown)
	require.ErrorIs(t, broken.Replace(ctx, "leaf-1", nil, nil), errDown)
	require.ErrorIs(t, broken.Delete(ctx, "leaf-1"), errDown)
	_, err = broken.List(ctx, "")
	require.ErrorIs(t, err, errDown)
}
