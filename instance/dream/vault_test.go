//go:build dreaming

package dream_test

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/secrets"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/vault"
)

// setSecret sets a project's secret through n's vault, once the vault can seal one:
// the keyring makes its first ring a moment after a cloud starts.
func setSecret(t *testing.T, n *instance.Instance, project, environment, name string, value []byte) {
	t.Helper()
	require.Eventually(t, func() bool {
		return n.Vault().Set(t.Context(), project, environment, name, value) == nil
	}, 90*time.Second, 200*time.Millisecond, "the vault never took the secret")
}

// The keyring and the vault end to end: a project's secret set on one node of a
// cloud of three, sealed under its environment's key in a ring the three made
// together, read on another, and that reader told when it changes.
func TestAProjectsSecretIsKeptByTheVaultUnderAKeyTheKeyringHolds(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies:   3,
		Services: []string{cm.Name, instance.Keyring, instance.VaultService},
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	pids := u.Pids()
	clientOn := func(pid string) *vault.Client {
		n, ok := u.Node(pid)
		require.True(t, ok)
		c := vault.NewClient(n.HostOf("dream-test"))
		t.Cleanup(func() { c.Close() })
		return c
	}
	writer, reader := clientOn(pids[0]), clientOn(pids[2])
	ctx := t.Context()

	// Every node found the cloud's genesis.yaml on its first boot, and its keyring
	// kept the genesis key: the ring it offers last.
	for _, pid := range pids {
		n, ok := u.Node(pid)
		require.True(t, ok)
		nodes := secrets.OnHost(n.HostOf("dream-test"))
		t.Cleanup(func() { nodes.Close() })
		api, err := nodes.At(n.ID())
		require.NoError(t, err)
		res, err := api.Rings(ctx, connect.NewRequest(&keyringv1.Empty{}))
		require.NoError(t, err)
		rings := res.Msg.GetRings()
		require.NotEmpty(t, rings)
		require.True(t, rings[len(rings)-1].GetGenesis(), "node %s kept no genesis ring", pid)
	}

	require.Eventually(t, func() bool {
		return writer.Set(ctx, "shop", "prod", "stripe", []byte("sk_live_1")) == nil
	}, 90*time.Second, 200*time.Millisecond, "the vault never took a secret: no ring yet, or no vault")

	require.Eventually(t, func() bool {
		got, err := reader.Secret(ctx, "shop", "prod", "stripe")
		return err == nil && string(got) == "sk_live_1"
	}, 60*time.Second, 100*time.Millisecond, "another node never read the secret")

	// Set again on the first node, the reader on the third is told and reads afresh.
	require.NoError(t, writer.Set(ctx, "shop", "prod", "stripe", []byte("sk_live_2")))
	require.Eventually(t, func() bool {
		got, err := reader.Secret(ctx, "shop", "prod", "stripe")
		return err == nil && string(got) == "sk_live_2"
	}, 60*time.Second, 100*time.Millisecond, "the reader kept a secret that changed")

	require.NoError(t, writer.Set(ctx, "shop", "prod", "db", []byte("user:pass")))
	require.Eventually(t, func() bool {
		names, err := reader.List(ctx, "shop", "prod")
		return err == nil && assert.ObjectsAreEqual([]string{"db", "stripe"}, names)
	}, 60*time.Second, 100*time.Millisecond)

	require.NoError(t, writer.Delete(ctx, "shop", "prod", "stripe"))
	require.Eventually(t, func() bool {
		_, err := reader.Secret(ctx, "shop", "prod", "stripe")
		return errors.Is(err, vault.ErrNotSet)
	}, 60*time.Second, 100*time.Millisecond, "a deleted secret was still served")
}
