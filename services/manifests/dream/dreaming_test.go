//go:build dreaming

package dream_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/mesh"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	manifests "github.com/taubyte/tau/services/manifests/client"
	manifestsDream "github.com/taubyte/tau/services/manifests/dream"

	manifestsv1 "github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1/manifestsv1connect"
)

// THIS IS THE PROPERTY A MAP CANNOT SHOW. pkg/manifests is a state machine over
// an injected store, and its package doc says replication is the store's
// question and not manifests'. That is a correct division and it is also a
// claim about something nothing in that package can test.
//
// So this is the test that pays for it: two manifests nodes in one cloud,
// each with its own kvdb, a publish sent over the wire to one of them, and the
// pointer read back over the wire from the OTHER. Nothing is faked but the
// cloud — real hosts, real gossipsub, real CRDT, the same code a node runs.
func TestAPublishOnOneNodeResolvesOnAnother(t *testing.T) {
	m, err := mesh.New(t.Context(), t.Name())
	require.NoError(t, err)
	defer m.Close()

	var pids []string
	for range 2 {
		node, err := manifestsDream.Start(m)
		require.NoError(t, err)
		pids = append(pids, node.ID().String())
	}
	require.Len(t, pids, 2, "two register nodes, so replication is a thing that can be observed")

	nodes := nodesByID(m)
	a, b := pids[0], pids[1]

	// Each node's host dials the other's, so every call below genuinely
	// crosses a stream rather than reaching into a service in this process.
	toB := dial(t, nodes[a], b)
	toA := dial(t, nodes[b], a)

	require.NoError(t, rpc.Retry{}.Repeat(t.Context(), published{}, func(ctx context.Context) error {
		_, err := toB.Publish(ctx, connect.NewRequest(&manifestsv1.PublishRequest{
			Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("memory: 64MB"),
		}))
		return err
	}))

	// The CRDT is eventually consistent, so the assertion is that it arrives,
	// not that it has already arrived.
	var pointer *manifestsv1.Pointer
	require.Eventually(t, func() bool {
		res, err := toA.Resolve(t.Context(), connect.NewRequest(&manifestsv1.ResolveRequest{
			Project: "shop", Environment: "prod",
		}))
		if err != nil {
			return false
		}
		pointer = res.Msg
		return true
	}, 30*time.Second, 250*time.Millisecond, "the pointer published on one node reached the other")

	require.Equal(t, uint64(1), pointer.GetRevision())

	// And the object it names came across too, which is the half that actually
	// carries the user's configuration.
	var obj *connect.Response[manifestsv1.CompiledProject]
	require.NoError(t, rpc.Retry{}.Repeat(t.Context(), rpc.Reads{}, func(ctx context.Context) error {
		obj, err = toA.Object(ctx, connect.NewRequest(&manifestsv1.ObjectRequest{Object: pointer.GetObject()}))
		return err
	}))
	require.Equal(t, []byte("memory: 64MB"), obj.Msg.GetCompiled())
}

// A node whose datastore cannot be opened runs no manifests, and says so: a file
// stands where the first peer's manifests directory would be made.
func TestStartFailsOnAPeerWhoseDatastoreCannotBeOpened(t *testing.T) {
	m, err := mesh.New(t.Context(), t.Name())
	require.NoError(t, err)
	defer m.Close()

	dir := filepath.Join(m.Root(), "peer-0")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, manifests.Descriptor.Name), nil, 0o600))

	_, err = manifestsDream.Start(m)
	require.ErrorContains(t, err, "datastore")
	require.Empty(t, m.Peers())
}

// published is when a publish is sent again: manifests takes a publication sent again
// after its answer was lost as the one it already made (State.publishedAgain).
type published struct{}

func (published) Again(err error) bool { return rpc.Lost(err) || rpctest.SendAgain(err) }

func nodesByID(m *mesh.Mesh) map[string]peer.Node {
	out := map[string]peer.Node{}
	for _, n := range m.Peers() {
		out[n.ID().String()] = n
	}
	return out
}

func dial(t *testing.T, from peer.Node, to string) manifestsv1connect.ManifestsServiceClient {
	t.Helper()
	id, err := libp2ppeer.Decode(to)
	require.NoError(t, err)

	c, err := rpc.NewClient(from.Host(), id, manifests.Protocol)
	require.NoError(t, err)
	t.Cleanup(c.Close)

	return manifestsv1connect.NewManifestsServiceClient(c.HTTP(), c.URL())
}
