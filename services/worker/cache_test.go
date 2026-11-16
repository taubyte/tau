package worker

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	invokesecret "github.com/taubyte/tau/pkg/invoke/secret"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/services/worker/cache"
)

// Only the wiring is tested here: one named database, opened on first need, closed
// with the node.

// grant is one cache entry as services/worker builds it.
func grant(handle string, settings map[string]string) invoke.Grant {
	return invoke.Grant{
		Kind: "cache", Label: "sessions", Handle: handle,
		Ops: []string{"get", "put", "delete", "list"}, Settings: settings,
	}
}

func backing(t *testing.T, mn *taupeer.Mocknet) (wasmtier.Caches, *memFactory) {
	t.Helper()

	n, _, factory := makeNode(t, mn, Config{Services: []string{Worker, Stats}})
	c, err := cache.New(cacheStores{node: n.Service})
	require.NoError(t, err)
	return c, factory
}

func TestEveryCacheSharesOneDatabase(t *testing.T) {
	mn := peertest.Net(t)
	c, factory := backing(t, mn)
	ctx := t.Context()

	for _, handle := range []string{"shop/prod/QmA", "shop/prod/QmB", "other/prod/QmA"} {
		_, err := c.Open(ctx, grant(handle, nil))
		require.NoError(t, err)
	}

	opened, _ := factory.counts()
	var caches int
	for _, name := range opened {
		if name == cacheDatabase {
			caches++
		}
	}
	require.Equal(t, 1, caches, "three caches, one database: %v", opened)
}

func TestTheCacheDatabaseIsClosedWithTheNode(t *testing.T) {
	mn := peertest.Net(t)
	n, _, factory := makeNode(t, mn, Config{Services: []string{Worker, Stats}})

	c, err := cache.New(cacheStores{node: n.Service})
	require.NoError(t, err)
	_, err = c.Open(t.Context(), grant("shop/prod/QmA", nil))
	require.NoError(t, err)

	require.NoError(t, n.Close())
	_, closed := factory.counts()
	require.Positive(t, closed)
}

func TestOneVaultServesTheWorkerAndTheTier(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker, Stats, Keyring, Vault}})
	ctx := t.Context()

	require.NoError(t, n.vault.Set(ctx, "shop", "prod", "QmStripe", []byte("sk_live")))

	grant := invoke.Grant{
		Kind: "secret", Label: "stripe", Handle: "shop/prod/QmStripe", Ops: []string{"get"},
	}

	value, err := n.vault.SecretFor(ctx, grant)
	require.NoError(t, err)
	require.Equal(t, "sk_live", string(value))

	// The worker's own path reads the same row.
	same, err := n.vault.Secret(ctx, "shop", "prod", "QmStripe")
	require.NoError(t, err)
	require.Equal(t, "sk_live", same)

	// AND A ROTATION IS SEEN, once the vault tells the cache it changed, which is the
	// whole reason the tier reads per call.
	require.NoError(t, n.vault.Set(ctx, "shop", "prod", "QmStripe", []byte("rotated")))
	require.Eventually(t, func() bool {
		value, err := n.vault.SecretFor(ctx, grant)
		return err == nil && string(value) == "rotated"
	}, 10*time.Second, 20*time.Millisecond, "a rotation never reached the tier")
}

func TestAnUnsetSecretIsTheTiersArm(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker, Stats, Keyring, Vault}})

	_, err := n.vault.SecretFor(t.Context(), invoke.Grant{
		Kind: "secret", Label: "stripe", Handle: "shop/prod/QmNeverSet", Ops: []string{"get"},
	})
	require.ErrorIs(t, err, invokesecret.ErrNotSet)
}

func TestAMalformedSecretHandleIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker, Stats, Keyring, Vault}})

	for _, handle := range []string{"", "shop", "shop/prod", "shop//QmStripe"} {
		_, err := n.vault.SecretFor(t.Context(), invoke.Grant{
			Kind: "secret", Label: "stripe", Handle: handle, Ops: []string{"get"},
		})
		require.ErrorContains(t, err, "does not address a secret", "handle %q", handle)
	}
}
