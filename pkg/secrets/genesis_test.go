package secrets

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring"
)

func newGenesisKey(t *testing.T) string {
	t.Helper()
	key, err := keyring.GenerateGenesis()
	require.NoError(t, err)
	return key
}

func sealedAs(t *testing.T, store Store, name string) *keyringv1.Sealed {
	t.Helper()
	raw, err := store.Get(t.Context(), name)
	require.NoError(t, err)
	sealed := new(keyringv1.Sealed)
	require.NoError(t, codec.DecodeNonEmpty(raw, sealed))
	return sealed
}

// leaderless closes all but the first keyring node of a cloud of three and waits for
// the survivor to see its raft has no leader.
func (c *cloud) leaderless() {
	c.t.Helper()
	require.NoError(c.t, c.rings[1].Close())
	require.NoError(c.t, c.rings[2].Close())
	require.Eventually(c.t, func() bool { return !newKeyringClient(c.nodes).healthy(c.t.Context()) },
		30*time.Second, 50*time.Millisecond, "the keyring kept a leader with one node of three")
}

func TestTheKeyringTakesGenesisYamlOnceAndOffersTheGenesisRingLast(t *testing.T) {
	c := newCloudFrom(t, 1, newGenesisKey(t))
	_, err := os.Stat(filepath.Join(c.keyed[0].Root(), genesis.Name))
	require.ErrorIs(t, err, os.ErrNotExist, "genesis.yaml outlived the boot that took it")

	rings, err := newKeyringClient(c.nodes).offered(t.Context())
	require.NoError(t, err)
	require.Len(t, rings, 2)
	assert.False(t, rings[0].GetGenesis())
	g := rings[1]
	assert.True(t, g.GetGenesis())
	assert.True(t, strings.HasPrefix(g.GetId(), "genesis-"))
	assert.EqualValues(t, 1, g.GetThreshold())
	assert.Empty(t, g.GetMembers(), "every keyring node holds the genesis ring, so it names none")
	assert.NotEqual(t, g.GetId(), best(rings).GetId(), "the genesis ring was chosen over a ring of the keyring")
}

func TestASecretSetWhileTheKeyringHasNoLeaderIsSealedUnderGenesisAndCounted(t *testing.T) {
	c := newCloudFrom(t, 3, newGenesisKey(t))
	ctx := t.Context()
	store := newMemory()
	auth, err := New(c.nodes, store, "auth", WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { auth.Close() })
	projects := c.secrets(newMemory())
	c.leaderless()

	require.NoError(t, auth.Set(ctx, "signing", "signing", []byte("ed25519")))
	require.NoError(t, auth.Set(ctx, "signing", "pepper", []byte("salt")))
	require.Eventually(t, func() bool { return auth.Transient() == 2 }, 30*time.Second, 20*time.Millisecond,
		"secrets sealed under genesis went uncounted")

	signing, pepper := sealedAs(t, store, "signing"), sealedAs(t, store, "pepper")
	assert.Zero(t, signing.GetVersion())
	assert.True(t, strings.HasPrefix(signing.GetRing(), "genesis-"))
	assert.NotEmpty(t, signing.GetGenesisR())
	assert.NotEmpty(t, signing.GetGenesisKey())
	assert.Equal(t, signing.GetGenesisR(), pepper.GetGenesisR(), "a second secret under one key minted a second genesis key")

	// A client with nothing hot opens them through the one node left.
	fresh, err := New(c.nodes, store, "auth", WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { fresh.Close() })
	got, err := fresh.Get(ctx, "signing")
	require.NoError(t, err)
	assert.Equal(t, "ed25519", string(got))

	// A project's secret never falls back.
	require.Error(t, projects.Set(ctx, "p/shop/prod", "stripe", []byte("sk")))

	// Without a leader there is nothing to move them to.
	require.Error(t, auth.Rotate(ctx))
	assert.Equal(t, 2, auth.Transient())
	require.Eventually(t, func() bool { return fresh.Transient() == 2 }, 30*time.Second, 20*time.Millisecond,
		"a client started over the store did not count what it found")
}

func TestRotationMovesWhatGenesisSealedToARingOfTheKeyring(t *testing.T) {
	key := newGenesisKey(t)
	store := newMemory()
	ctx := t.Context()
	down := newCloudFrom(t, 3, key)
	sealer, err := New(down.nodes, store, "cm", WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { sealer.Close() })
	down.leaderless()
	require.NoError(t, sealer.Set(ctx, "domain", "domain", []byte("ec-key")))
	require.Zero(t, sealedAs(t, store, "domain").GetVersion())

	// A keyring whose nodes took the same genesis.yaml, with a leader and a ring.
	up := newCloudFrom(t, 1, key)
	s, err := New(up.nodes, store, "cm", WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	got, err := s.Get(ctx, "domain")
	require.NoError(t, err)
	assert.Equal(t, "ec-key", string(got))

	require.NoError(t, s.Rotate(ctx))
	assert.Zero(t, s.Transient(), "a rotation with a keyring able to keep a key left a secret on genesis")
	moved := sealedAs(t, store, "domain")
	assert.EqualValues(t, 1, moved.GetVersion())
	assert.False(t, strings.HasPrefix(moved.GetRing(), "genesis-"))
	assert.Empty(t, moved.GetGenesisR())
	got, err = s.Get(ctx, "domain")
	require.NoError(t, err)
	assert.Equal(t, "ec-key", string(got))

	// Written again, it goes under the key the rotation stored, not genesis.
	require.NoError(t, s.Set(ctx, "domain", "domain", []byte("ec-key-2")))
	assert.EqualValues(t, 1, sealedAs(t, store, "domain").GetVersion())
}

func TestWithoutAGenesisRingTheFallbackFailsClosed(t *testing.T) {
	c := newCloud(t, 3)
	s, err := New(c.nodes, newMemory(), "auth", WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	c.leaderless()
	require.ErrorIs(t, s.Set(t.Context(), "signing", "signing", []byte("v")), ErrNoGenesis)
}

func TestAGenesisSealedSecretNeedsANodeHoldingThatGenesisRing(t *testing.T) {
	store := newMemory()
	ctx := t.Context()
	down := newCloudFrom(t, 3, newGenesisKey(t))
	sealer, err := New(down.nodes, store, "auth", WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { sealer.Close() })
	down.leaderless()
	require.NoError(t, sealer.Set(ctx, "signing", "signing", []byte("v")))

	// Another cloud, another genesis key: nothing there opens it.
	other := newCloudFrom(t, 1, newGenesisKey(t))
	s, err := New(other.nodes, store, "auth", WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	_, err = s.Get(ctx, "signing")
	require.Error(t, err)

	// And with no keyring at all, neither sealing nor opening under genesis works.
	lone, err := New(none{}, store, "auth", WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { lone.Close() })
	require.ErrorIs(t, lone.Set(ctx, "signing", "x", []byte("v")), ErrNoKeyring)
	_, err = lone.openGenesisKey(ctx, sealedAs(t, store, "signing"))
	require.ErrorIs(t, err, ErrNoKeyring)
}

// openGenesisKey opens the key a genesis-sealed secret carries, nothing hot.
func (s *Secrets) openGenesisKey(ctx context.Context, sealed *keyringv1.Sealed) ([]byte, error) {
	return s.kr.openGenesis(ctx, &keyringv1.StoredKey{Ref: sealed.GetKey(), Ring: sealed.GetRing(), R: sealed.GetGenesisR(), Encrypted: sealed.GetGenesisKey()})
}
