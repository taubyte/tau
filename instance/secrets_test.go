package instance

import (
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/services/vault"
	vaultService "github.com/taubyte/tau/services/vault"
)

// The vault's write half, the methods `tau secret set` reaches; fleet_test covers
// reads.

// setOnceARing sets a secret once the keyring has made its first ring: a vault seals
// nothing before there is one to keep its key in.
func setOnceARing(t *testing.T, v *vault.Client, project, environment, name string, value []byte) {
	t.Helper()
	require.Eventually(t, func() bool {
		return v.Set(t.Context(), project, environment, name, value) == nil
	}, 30*time.Second, 20*time.Millisecond, "the vault never took a secret")
}

func TestTheDevelopersHalfWritesWhereTheRequestPathReads(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Manifests, service.Worker, service.Stats, service.Keyring, service.Vault}})
	require.NoError(t, n.Start(t.Context()))
	v := vaultOf(t, n)
	setOnceARing(t, v, "shop", "prod", secretID, []byte("sk_live"))

	names, err := v.List(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, []string{secretID}, names)

	value, err := v.Secret(t.Context(), "shop", "prod", secretID)
	require.NoError(t, err)
	require.Equal(t, "sk_live", value)

	// AN ENVIRONMENT IS PART OF THE ADDRESS. Staging's secrets are not
	// production's, and a list that crossed them would hand a developer the
	// wrong name to reference.
	staging, err := v.List(t.Context(), "shop", "staging")
	require.NoError(t, err)
	require.Empty(t, staging)

	require.NoError(t, v.Delete(t.Context(), "shop", "prod", secretID))
	names, err = v.List(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Empty(t, names)
}

func TestTheWriteHalfGoesToWhicheverNodeHoldsTheVault(t *testing.T) {
	mn := peertest.Net(t)
	nodes, _ := fleet(t,
		mn, Config{Services: []string{service.Manifests, service.Keyring, service.Vault, service.Stats}},
		Config{Services: []string{service.Worker, service.Stats}},
	)
	holder, frontend := nodes[0], nodes[1]

	finds(t, frontend, vaultService.Protocol)

	setOnceARing(t, vaultOf(t, frontend), "shop", "prod", secretID, []byte("sk_live"))

	// READ IT BACK ON THE NODE THAT HOLDS IT, not through the same stream that
	// wrote it — that is what makes this a write to the vault rather than to a
	// cache in front of one.
	value, err := vaultOf(t, holder).Secret(t.Context(), "shop", "prod", secretID)
	require.NoError(t, err)
	require.Equal(t, "sk_live", value)

	names, err := vaultOf(t, frontend).List(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, []string{secretID}, names)

	require.NoError(t, vaultOf(t, frontend).Delete(t.Context(), "shop", "prod", secretID))
	names, err = vaultOf(t, holder).List(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Empty(t, names)
}

func TestAWriteWithNoVaultAnywhereIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Manifests}})
	require.NoError(t, n.Start(t.Context()))

	// This node runs no vault and finds no node running one, so the
	// vault has nothing to open — which is the shape a `Services` list that
	// forgot the vault produces.
	v := vaultOf(t, n)

	require.ErrorIs(t, v.Set(t.Context(), "shop", "prod", secretID, []byte("x")), vaultService.ErrNoVault)
	require.ErrorIs(t, v.Delete(t.Context(), "shop", "prod", secretID), vaultService.ErrNoVault)

	_, err := v.List(t.Context(), "shop", "prod")
	require.ErrorIs(t, err, vaultService.ErrNoVault)

	_, err = v.Secret(t.Context(), "shop", "prod", secretID)
	require.ErrorIs(t, err, vaultService.ErrNoVault)
}
