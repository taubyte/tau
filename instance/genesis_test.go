package instance

import (
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/genesis"
	keyringv2 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v2"
	"github.com/taubyte/tau/pkg/secrets"
	"github.com/taubyte/tau/services/keyring"
)

func TestANodeGivesItsServicesGenesisYamlOnceThenRemovesIt(t *testing.T) {
	mn := peertest.Net(t)
	root := t.TempDir()
	key, err := keyring.GenerateGenesis()
	require.NoError(t, err)
	path := filepath.Join(root, genesis.Name)
	require.NoError(t, genesis.File{Key: key}.Write(path))

	n, _, _ := makeNode(t, mn, Config{Root: root, Services: []string{Register, Stats, Keyring}})
	require.NoError(t, n.Start(t.Context()))

	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist, "genesis.yaml outlived the boot that took it")
	_, held := service.Get[*genesis.File](n.HostOf("test"))
	assert.False(t, held, "the node still holds genesis.yaml after its services kept it")

	nodes := secrets.OnHost(n.HostOf("test"))
	t.Cleanup(func() { nodes.Close() })
	api, err := nodes.At(n.ID())
	require.NoError(t, err)
	res, err := api.Rings(t.Context(), connect.NewRequest(&keyringv2.Empty{}))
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

	n, _, _ := makeNode(t, mn, Config{Root: root, Services: []string{Register, Stats, Keyring}})
	require.ErrorIs(t, n.Start(t.Context()), genesis.ErrNoKey)
	_, err := os.Stat(path)
	require.NoError(t, err)
}
