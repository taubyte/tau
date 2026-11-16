package manifests

import (
	"testing"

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

	table := TableOn(n)
	t.Cleanup(func() { table.Close() })
	got, err := table.Now(t.Context())
	require.NoError(t, err)
	envs, err := got.Environments(t.Context(), "shop")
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

	table := TableOn(from)
	t.Cleanup(func() { table.Close() })
	got, err := table.Now(ctx)
	require.NoError(t, err)
	envs, err := got.Environments(ctx, "shop")
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, envs)
	_, err = got.Resolve(ctx, "QmNobody", "prod")
	require.ErrorIs(t, err, ErrNotPublished)
}
