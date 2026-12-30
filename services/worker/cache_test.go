package worker

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	invokesecret "github.com/taubyte/tau/pkg/invoke/secret"
	"github.com/taubyte/tau/services/worker/cache"
)

// grant is one cache entry as services/worker builds it.
func grant(handle string, settings map[string]string) invoke.Grant {
	return invoke.Grant{
		Kind: "cache", Label: "sessions", Handle: handle,
		Ops: []string{"get", "put", "delete", "list"}, Settings: settings,
	}
}

// A cache is the primitives service's: the worker opens no database for one, and a
// call on it is asked of the primitives service, refused here where none answers.
func TestACacheIsAskedOfThePrimitivesService(t *testing.T) {
	mn := peertest.Net(t)
	n, _, factory := makeNode(t, mn, Config{Services: []string{Worker}})
	before, _ := factory.counts()
	c, err := cache.New(n.syncs)
	require.NoError(t, err)
	opened, err := c.Open(t.Context(), grant("shop/prod/QmA", nil))
	require.NoError(t, err)
	_, err = opened.Get(t.Context(), "k")
	require.Error(t, err, "no primitives service answers")
	after, _ := factory.counts()
	require.Equal(t, before, after, "the worker opened a database for a cache")
}

func TestOneVaultServesTheWorkerAndTheTier(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker, Keyring, Vault}})
	ctx := t.Context()

	require.NoError(t, rpctest.Sent(t, func() error { return n.vault.Set(ctx, "shop", "prod", "QmStripe", []byte("sk_live")) }))

	grant := invoke.Grant{
		Kind: "secret", Label: "stripe", Handle: "shop/prod/QmStripe", Ops: []string{"get"},
	}

	value, err := rpctest.Again(t, func() ([]byte, error) { return n.vault.SecretFor(ctx, grant) })
	require.NoError(t, err)
	require.Equal(t, "sk_live", string(value))

	// The worker's own path reads the same row.
	same, err := rpctest.Again(t, func() (string, error) { return n.vault.Secret(ctx, "shop", "prod", "QmStripe") })
	require.NoError(t, err)
	require.Equal(t, "sk_live", same)

	// AND A ROTATION IS SEEN, once the vault tells the cache it changed, which is the
	// whole reason the tier reads per call.
	require.NoError(t, rpctest.Sent(t, func() error { return n.vault.Set(ctx, "shop", "prod", "QmStripe", []byte("rotated")) }))
	require.Eventually(t, func() bool {
		value, err := n.vault.SecretFor(ctx, grant)
		return err == nil && string(value) == "rotated"
	}, 10*time.Second, 20*time.Millisecond, "a rotation never reached the tier")
}

func TestAnUnsetSecretIsTheTiersArm(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker, Keyring, Vault}})

	_, err := rpctest.Again(t, func() ([]byte, error) {
		return n.vault.SecretFor(t.Context(), invoke.Grant{
			Kind: "secret", Label: "stripe", Handle: "shop/prod/QmNeverSet", Ops: []string{"get"},
		})
	})
	require.ErrorIs(t, err, invokesecret.ErrNotSet)
}

func TestAMalformedSecretHandleIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker, Keyring, Vault}})

	for _, handle := range []string{"", "shop", "shop/prod", "shop//QmStripe"} {
		_, err := n.vault.SecretFor(t.Context(), invoke.Grant{
			Kind: "secret", Label: "stripe", Handle: handle, Ops: []string{"get"},
		})
		require.ErrorContains(t, err, "does not address a secret", "handle %q", handle)
	}
}
