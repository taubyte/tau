package client

import (
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
)

// plmNode is a node serving plm's protocol, answering nothing on it.
func plmNode(t *testing.T, mn *peer.Mocknet) peer.Node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	serve(t, p.Host(), Protocol, http.NotFoundHandler())
	return p
}

func TestOthersAreThePlmNodesDiscoveryFindsLeavingThisOneOut(t *testing.T) {
	mn := peertest.Net(t)
	here := plmNode(t, mn)
	elsewhere := others{node: here}

	require.Empty(t, elsewhere.Known(), "nothing found is nobody")
	_, err := elsewhere.Any(t.Context())
	require.ErrorIs(t, err, discovery.ErrNoPeers)

	far, farther := plmNode(t, mn), plmNode(t, mn)
	servicetest.Meet(t, mn, here, far, Protocol)
	servicetest.Meet(t, mn, here, farther, Protocol)
	servicetest.Finds(t, here, Protocol, here.ID())
	both := []libp2ppeer.ID{far.ID(), farther.ID()}
	require.ElementsMatch(t, both, elsewhere.Known(), "this node does not dial itself")

	first, err := elsewhere.Any(t.Context())
	require.NoError(t, err)
	require.Contains(t, both, first)
	two, err := elsewhere.Peers(t.Context(), 2)
	require.NoError(t, err)
	require.ElementsMatch(t, both, two)
	one, err := elsewhere.Peers(t.Context(), 1)
	require.NoError(t, err)
	require.Len(t, one, 1)
	elsewhere.Failed(far.ID())
}

func TestABuildNodeThatKnowsNoOtherIsToldSoAtOnce(t *testing.T) {
	mn := peertest.Net(t)
	here := plmNode(t, mn)
	servicetest.Finds(t, here, Protocol, here.ID())

	_, err := others{node: here}.Peers(t.Context(), 4)
	require.ErrorIs(t, err, discovery.ErrNoPeers, "the only plm node it knows is itself")

	elsewhere := New(here).Others()
	t.Cleanup(func() { elsewhere.Close() })
	// A LOG READ CARRIES NO DEADLINE, so this is the call that waited for a build
	// node a one-node cloud never has.
	_, err = elsewhere.Snapshot(t.Context(), "job-1", 1, 0, func(*plmv1.Job_Event) error { return nil })
	require.ErrorIs(t, err, ErrNoBackend)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}
