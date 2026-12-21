package manifests

import (
	"testing"

	"github.com/taubyte/tau/services/manifests/client"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

// The table on manifests' own node is reached over the route the node keeps to
// itself, and answers what that manifests holds.
func TestTheTableOnTheSameNodeIsReached(t *testing.T) {
	mn := peertest.Net(t)
	n := mockNode(t, mn)
	startRegister(t, n)

	table := client.TableOn(n)
	t.Cleanup(func() { table.Close() })
	envs, err := table.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, envs)
	at, held := table.At()
	require.True(t, held)
	require.Equal(t, n.ID(), at)
}

func TestTheTableReachesARegisterElsewhere(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	at, from := mockNode(t, mn), mockNode(t, mn)
	startRegister(t, at)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, from.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: at.ID(), Addrs: at.Host().Addrs()}))
	from.finding = finding{at.ID()}

	table := client.TableOn(from)
	t.Cleanup(func() { table.Close() })
	envs, err := table.Environments(ctx, "shop")
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, envs)
	_, err = table.Resolve(ctx, "QmNobody", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished)

	// A DEPLOY PUBLISHES THROUGH IT, and reads back what it published.
	id, err := table.Publish(ctx, client.Publication{Project: "shop", Environment: "preview", Revision: 1, Compiled: []byte("preview")})
	require.NoError(t, err)
	m, current, err := table.Manifest(ctx, "shop", "preview")
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte("preview")), id)
	require.Equal(t, id, m.Object)
	require.NotEmpty(t, current)
	require.Equal(t, uint64(1), m.Revision)
	pointer, err := table.Resolve(ctx, "shop", "preview")
	require.NoError(t, err)
	compiled, err := table.Object(ctx, pointer.Object)
	require.NoError(t, err)
	require.Equal(t, []byte("preview"), compiled)
}

// With no manifests on the network, each call says so once the retry runs out.
func TestTheTableWithNoRegisterFails(t *testing.T) {
	ctx := t.Context()
	table := client.TableOn(mockNode(t, peertest.Net(t)))
	t.Cleanup(func() { table.Close() })
	_, err := table.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("x")})
	require.Error(t, err)
	_, _, err = table.Manifest(ctx, "shop", "prod")
	require.Error(t, err)
	_, err = table.Object(ctx, "id")
	require.Error(t, err)
	_, held := table.At()
	require.False(t, held)
}
