package worker

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	vaultService "github.com/taubyte/tau/services/vault"
)

func TestEveryBackingOpensItsDatabaseByName(t *testing.T) {
	type opener func(*node) (any, error)
	for name, open := range map[string]opener{
		cacheDatabase:     func(n *node) (any, error) { return cacheStores{node: n.Service}.Store() },
		admissionDatabase: func(n *node) (any, error) { return admissionStores{node: n.Service}.Store() },
		volumeDatabase:    func(n *node) (any, error) { return volumeStores{node: n.Service}.Store() },
	} {
		t.Run(name, func(t *testing.T) {
			refused := errors.New("disk full")
			_, err := open(overDouble(t, &memFactory{err: refused}))
			require.ErrorIs(t, err, refused)

			factory := &memFactory{}
			n := overDouble(t, factory)
			rows, err := open(n)
			require.NoError(t, err)
			require.NotNil(t, rows)
			opened, _ := factory.counts()
			require.Equal(t, []string{name}, opened)
			require.Len(t, n.closers, 1, "the database is closed with the node")
		})
	}
}

func TestTheVolumeBackingIsOnePerNode(t *testing.T) {
	none, err := (&Service{}).disksOrNil()
	require.NoError(t, err)
	require.Nil(t, none)

	n := &Service{root: t.TempDir()}
	first, err := n.disksOrNil()
	require.NoError(t, err)
	require.NotNil(t, first)
	again, err := n.disksOrNil()
	require.NoError(t, err)
	require.Same(t, first, again)
	require.Len(t, n.closers, 1)
}

func TestAStreamCredentialNeedsAVault(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}})
	_, err := vaultSecrets{node: n.Service}.Secret(t.Context(), "shop", "prod", "dbpass")
	require.ErrorIs(t, err, vaultService.ErrNoVault)
}
