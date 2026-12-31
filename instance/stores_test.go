package instance

import (
	"testing"

	"github.com/ipfs/go-datastore"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/raft"
)

// Each service a node runs keeps what it keeps apart: a datastore of its own, and
// databases and raft groups over it, none of them the node's or another service's.
// Blocks are the node's: every service reads and writes them through the node's one
// DAG, and keeps what it needs by pinning it in its own name.
func TestEachServiceKeepsWhatItKeepsApart(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Auth, service.Builder}})
	require.NoError(t, n.Start(ctx))

	auth, builder := n.HostOf(service.Auth), n.HostOf(service.Builder)
	require.Equal(t, n.ID(), auth.Peer().ID(), "a service's scope is of its node")

	key := datastore.NewKey("/kept")
	require.NoError(t, auth.Peer().Store().Put(ctx, key, []byte("auth's")))
	for name, other := range map[string]peer.Node{"builder": builder.Peer(), "the node": n.Node} {
		has, err := other.Store().Has(ctx, key)
		require.NoError(t, err)
		require.False(t, has, "%s reads what auth keeps", name)
	}
	authDAG, err := auth.Peer().DAG()
	require.NoError(t, err)
	builderDAG, err := builder.Peer().DAG()
	require.NoError(t, err)
	require.Same(t, authDAG, builderDAG)
	nodeDAG, err := n.Node.DAG()
	require.NoError(t, err)
	require.Same(t, nodeDAG, authDAG)

	authDBs, ok := service.Get[service.Databases](auth)
	require.True(t, ok)
	builderDBs, ok := service.Get[service.Databases](builder)
	require.True(t, ok)
	require.NotSame(t, authDBs, builderDBs)
	_, ok = service.Get[raft.Groups](auth)
	require.True(t, ok, "a service opens its raft groups over its scope")

	require.Same(t, auth, n.HostOf(service.Auth), "a service has one host")
	require.Equal(t, n.Node, n.HostOf("nothing runs here").Peer(), "a name nothing was made for sees the node")
}
