package instance

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/genesis"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring"
	keyringclient "github.com/taubyte/tau/services/keyring/client"
)

func TestANodeGivesItsServicesGenesisYamlOnceThenRemovesIt(t *testing.T) {
	mn := peertest.Net(t)
	root := t.TempDir()
	key, err := keyring.GenerateGenesis()
	require.NoError(t, err)
	path := filepath.Join(root, genesis.Name)
	require.NoError(t, genesis.File{Key: key}.Write(path))

	n, _, _ := makeNode(t, mn, Config{Root: root, Services: []string{service.Manifests, service.Keyring}})
	require.NoError(t, n.Start(t.Context()))

	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(root, genesis.Booted))
		return err == nil
	}, 5*time.Second, 20*time.Millisecond, "the first boot left no record of itself")
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist, "genesis.yaml outlived the boot that took it")
	_, held := service.Get[*genesis.File](n.HostOf("test"))
	assert.False(t, held, "the node still holds genesis.yaml after its services kept it")

	nodes := keyringclient.New(n.HostOf("test").Peer())
	t.Cleanup(func() { nodes.Close() })
	api, err := nodes.At(n.ID())
	require.NoError(t, err)
	res, err := api.Rings(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
	require.NoError(t, err)
	rings := res.Msg.GetRings()
	require.NotEmpty(t, rings)
	assert.True(t, rings[len(rings)-1].GetGenesis(), "the keyring did not keep the genesis key")
}

func TestABadGenesisYamlStopsTheBootAndStays(t *testing.T) {
	mn := peertest.Net(t)
	root := t.TempDir()
	path := filepath.Join(root, genesis.Name)
	require.NoError(t, os.WriteFile(path, []byte("secrets: {}\n"), 0o600))

	n, _, _ := makeNode(t, mn, Config{Root: root, Services: []string{service.Manifests, service.Keyring}})
	require.ErrorIs(t, n.Start(t.Context()), genesis.ErrNoKey)
	_, err := os.Stat(path)
	require.NoError(t, err)
}

// A genesis.yaml put in the root of a node that has booted is removed unread: the
// node boots, and its keyring keeps no genesis key from it.
func TestAGenesisYamlAfterTheFirstBootIsRemovedUnread(t *testing.T) {
	mn := peertest.Net(t)
	root := t.TempDir()
	require.NoError(t, genesis.Boot(root))
	key, err := keyring.GenerateGenesis()
	require.NoError(t, err)
	path := filepath.Join(root, genesis.Name)
	require.NoError(t, genesis.File{Key: key}.Write(path))

	n, _, _ := makeNode(t, mn, Config{Root: root, Services: []string{service.Manifests, service.Keyring}})
	require.NoError(t, n.Start(t.Context()))
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist, "a genesis.yaml after the first boot stayed")

	nodes := keyringclient.New(n.HostOf("test").Peer())
	t.Cleanup(func() { nodes.Close() })
	api, err := nodes.At(n.ID())
	require.NoError(t, err)
	res, err := api.Rings(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
	require.NoError(t, err)
	for _, r := range res.Msg.GetRings() {
		assert.False(t, r.GetGenesis(), "the keyring kept a genesis key from a genesis.yaml after the first boot")
	}
}
