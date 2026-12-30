package client_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client"
)

func newGenesisKey(t *testing.T) string {
	t.Helper()
	key, err := client.GenerateGenesis()
	require.NoError(t, err)
	return key
}

func sealedAs(t *testing.T, store client.Store, name string) *keyringv1.Sealed {
	t.Helper()
	raw, err := store.Get(t.Context(), name)
	require.NoError(t, err)
	sealed := new(keyringv1.Sealed)
	require.NoError(t, codec.DecodeNonEmpty(raw, sealed))
	return sealed
}

// leaderless closes all but the first keyring node of a cloud of three and waits for
// the survivor to say its raft has no leader: a node that did not answer says
// nothing.
func (c *cloud) leaderless() {
	c.t.Helper()
	require.NoError(c.t, c.rings[1].Close())
	require.NoError(c.t, c.rings[2].Close())
	require.Eventually(c.t, func() bool {
		healthy, err := c.nodes.Health(c.t.Context())
		return err == nil && !healthy
	}, 30*time.Second, 50*time.Millisecond, "the keyring kept a leader with one node of three")
}

func TestTheKeyringTakesGenesisYamlOnceAndOffersTheGenesisRingLast(t *testing.T) {
	c := newCloudFrom(t, 1, newGenesisKey(t))
	_, err := os.Stat(filepath.Join(c.keyed[0].Root(), genesis.Name))
	require.ErrorIs(t, err, os.ErrNotExist, "genesis.yaml outlived the boot that took it")

	rings, err := rpctest.Again(t, func() ([]*keyringv1.Ring, error) { return c.nodes.Offered(t.Context()) })
	require.NoError(t, err)
	require.Len(t, rings, 2)
	assert.False(t, rings[0].GetGenesis())
	g := rings[1]
	assert.True(t, g.GetGenesis())
	assert.True(t, strings.HasPrefix(g.GetId(), "genesis-"))
	assert.EqualValues(t, 1, g.GetThreshold())
	assert.Empty(t, g.GetPeers(), "every keyring node holds the genesis ring, so it names none")
	assert.NotEqual(t, g.GetId(), client.Best(rings).GetId(), "the genesis ring was chosen over a ring of the keyring")
}

func TestASecretSetWhileTheKeyringHasNoLeaderIsSealedUnderGenesisAndCounted(t *testing.T) {
	c := newCloudFrom(t, 3, newGenesisKey(t))
	ctx := t.Context()
	store := newMemory()
	auth := c.as("auth", store, client.WithGenesisFallback())
	projects := c.secrets(newMemory())
	c.leaderless()

	require.NoError(t, rpctest.Sent(t, func() error { return auth.Set(ctx, "signing", "signing", []byte("ed25519")) }))
	require.NoError(t, rpctest.Sent(t, func() error { return auth.Set(ctx, "signing", "pepper", []byte("salt")) }))
	require.Eventually(t, func() bool { return auth.Transient() == 2 }, 30*time.Second, 20*time.Millisecond,
		"secrets sealed under genesis went uncounted")

	signing, pepper := sealedAs(t, store, "signing"), sealedAs(t, store, "pepper")
	assert.Zero(t, signing.GetVersion())
	assert.True(t, strings.HasPrefix(signing.GetRing(), "genesis-"))
	assert.NotEmpty(t, signing.GetGenesisR())
	assert.NotEmpty(t, signing.GetGenesisKey())
	assert.Equal(t, signing.GetGenesisR(), pepper.GetGenesisR(), "a second secret under one key minted a second genesis key")

	// A client with nothing hot opens them through the one node left.
	fresh := c.as("auth", store, client.WithGenesisFallback())
	got, err := rpctest.Again(t, func() ([]byte, error) { return fresh.Get(ctx, "signing") })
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
	sealer := down.as("cm", store, client.WithGenesisFallback())
	down.leaderless()
	require.NoError(t, rpctest.Sent(t, func() error { return sealer.Set(ctx, "domain", "domain", []byte("ec-key")) }))
	require.Zero(t, sealedAs(t, store, "domain").GetVersion())

	// A keyring whose nodes took the same genesis.yaml, with a leader and a ring.
	up := newCloudFrom(t, 1, key)
	s := up.as("cm", store, client.WithGenesisFallback())
	got, err := rpctest.Again(t, func() ([]byte, error) { return s.Get(ctx, "domain") })
	require.NoError(t, err)
	assert.Equal(t, "ec-key", string(got))

	require.NoError(t, rpctest.Sent(t, func() error { return s.Rotate(ctx) }))
	assert.Zero(t, s.Transient(), "a rotation with a keyring able to keep a key left a secret on genesis")
	moved := sealedAs(t, store, "domain")
	assert.EqualValues(t, 1, moved.GetVersion())
	assert.False(t, strings.HasPrefix(moved.GetRing(), "genesis-"))
	assert.Empty(t, moved.GetGenesisR())
	got, err = rpctest.Again(t, func() ([]byte, error) { return s.Get(ctx, "domain") })
	require.NoError(t, err)
	assert.Equal(t, "ec-key", string(got))

	// Written again, it goes under the key the rotation stored, not genesis. A write
	// the network kept from the keyring falls back to genesis, as it should, so the
	// write is made again until one has the keyring's answer intact.
	for {
		before := up.faults()
		require.NoError(t, rpctest.Sent(t, func() error { return s.Set(ctx, "domain", "domain", []byte("ec-key-2")) }))
		version := sealedAs(t, store, "domain").GetVersion()
		if up.faults() == before {
			assert.EqualValues(t, 1, version)
			break
		}
		assert.Contains(t, []uint64{0, 1}, version, "a write was sealed under neither the rotation's key nor genesis")
	}
}

func TestWithoutAGenesisRingTheFallbackFailsClosed(t *testing.T) {
	c := newCloud(t, 3)
	s := c.as("auth", newMemory(), client.WithGenesisFallback())
	c.leaderless()
	// Why the write fails is the keyring's own answer only when the network carried
	// it intact. It fails closed either way: refused, or with a code to send again.
	for {
		before := c.faults()
		err := s.Set(t.Context(), "signing", "signing", []byte("v"))
		if c.faults() == before {
			require.ErrorIs(t, err, client.ErrNoGenesis)
			return
		}
		require.True(t, errors.Is(err, client.ErrNoGenesis) || rpctest.SendAgain(err), "a write failed with a code no caller sends again: %v", err)
	}
}

func TestAGenesisSealedSecretNeedsANodeHoldingThatGenesisRing(t *testing.T) {
	store := newMemory()
	ctx := t.Context()
	down := newCloudFrom(t, 3, newGenesisKey(t))
	sealer := down.as("auth", store, client.WithGenesisFallback())
	down.leaderless()
	require.NoError(t, rpctest.Sent(t, func() error { return sealer.Set(ctx, "signing", "signing", []byte("v")) }))

	// Another cloud, another genesis key: nothing there opens it.
	other := newCloudFrom(t, 1, newGenesisKey(t))
	s := other.as("auth", store, client.WithGenesisFallback())
	_, err := s.Get(ctx, "signing")
	require.Error(t, err)

	// And with no keyring at all, neither sealing nor opening under genesis works.
	lone, err := alone(t).Secrets(store, "auth", client.WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { lone.Close() })
	require.ErrorIs(t, lone.Set(ctx, "signing", "x", []byte("v")), client.ErrUnreachable)
	_, err = lone.OpenGenesisKey(ctx, sealedAs(t, store, "signing"))
	require.ErrorIs(t, err, client.ErrUnreachable)
}
