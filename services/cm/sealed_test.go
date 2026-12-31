package cm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/p2p/peer/peertest"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// one is a sealed secret as the keyring client's Secrets hands it over.
func one(t *testing.T, ciphertext string) []byte {
	t.Helper()
	return under(t, "c", ciphertext)
}

// under is a sealed secret under one stored copy of its key's version.
func under(t *testing.T, copyID, ciphertext string) []byte {
	t.Helper()
	b, err := (&keyringv1.Sealed{Key: &keyringv1.KeyRef{Owner: Name, Name: []string{"leaf", "x"}}, Version: 2, Copy: copyID, Ring: "r", Nonce: []byte("n"), Ciphertext: []byte(ciphertext)}).MarshalVT()
	require.NoError(t, err)
	return b
}

// cm's sealed secrets are rows of its database, one column per field of the
// keyring's sealed message: a Replace never over a newer set.
func TestCmsSealedSecretsAreRowsOfItsDatabase(t *testing.T) {
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	db := database(t, p, nil)
	ctx := t.Context()
	s := sealed{&Store{host: p.Host(), db: db, group: db.Group()}}

	_, err := s.Get(ctx, "leaf-1")
	require.ErrorIs(t, err, keyring.ErrNotFound, "before the tables are made")
	names, err := s.List(ctx, "")
	require.NoError(t, err)
	require.Empty(t, names)

	require.ErrorIs(t, s.Replace(ctx, "leaf-1", one(t, "x"), one(t, "y")), keyring.ErrChanged)
	require.NoError(t, s.Put(ctx, "leaf-1", one(t, "one")))
	require.NoError(t, s.Put(ctx, "leaf-1", one(t, "two")))
	got, err := s.Get(ctx, "leaf-1")
	require.NoError(t, err)
	want, err := decodeSealed(one(t, "two"))
	require.NoError(t, err)
	have, err := decodeSealed(got)
	require.NoError(t, err)
	assert.True(t, proto.Equal(want, have), "%v is not %v", have, want)

	require.ErrorIs(t, s.Replace(ctx, "leaf-1", one(t, "one"), one(t, "resealed")), keyring.ErrChanged, "a Replace over a newer set")
	require.ErrorIs(t, s.Replace(ctx, "leaf-1", under(t, "other", "two"), one(t, "resealed")), keyring.ErrChanged, "a Replace of a secret under another copy")
	require.NoError(t, s.Replace(ctx, "leaf-1", got, one(t, "two, resealed")))
	got, err = s.Get(ctx, "leaf-1")
	require.NoError(t, err)
	require.Equal(t, one(t, "two, resealed"), got)

	genesis, err := (&keyringv1.Sealed{Key: &keyringv1.KeyRef{Owner: Name, Name: []string{"cloud"}}, Ring: "genesis", Ciphertext: []byte("c"), GenesisR: []byte("r"), GenesisKey: []byte("k")}).MarshalVT()
	require.NoError(t, err)
	require.NoError(t, s.Put(ctx, "domain-key/1", genesis))
	got, err = s.Get(ctx, "domain-key/1")
	require.NoError(t, err)
	require.Equal(t, genesis, got, "a secret sealed to the genesis ring keeps its key")
	require.NoError(t, s.Put(ctx, "domain-key/2", one(t, "k")))
	names, err = s.List(ctx, "domain-key/")
	require.NoError(t, err)
	assert.Equal(t, []string{"domain-key/1", "domain-key/2"}, names)
	require.NoError(t, s.Delete(ctx, "domain-key/1"))
	_, err = s.Get(ctx, "domain-key/1")
	require.ErrorIs(t, err, keyring.ErrNotFound)
	names, err = s.List(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"domain-key/2", "leaf-1"}, names, "a listing kept a deleted one")

	require.Error(t, s.Put(ctx, "garbled", []byte("not a sealed message")))
	require.Error(t, s.Replace(ctx, "leaf-1", []byte("not one"), one(t, "x")))
	require.Error(t, s.Replace(ctx, "leaf-1", got, []byte("not one")))

	require.NoError(t, db.Close())
	_, err = s.Get(ctx, "leaf-1")
	require.Error(t, err)
	_, err = s.List(ctx, "")
	require.Error(t, err)
	require.Error(t, s.Delete(ctx, "leaf-1"))
}
