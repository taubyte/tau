package worker

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
)

// A worker calling a workload names it to placement by its handle, as a gateway does:
// a channel's far end, a delivery's subscriber or consumer, and a model served on a
// port.

// The fixtures' handles: compiled's checkout, and servedOnAPort's whoami.
var (
	checkoutHandle = specs.Handle("shop", "prod", "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8")
	whoamiHandle   = specs.Handle("shop", "prod", "016a1c7b-5cd0-42b6-8c17-e012a1bce602")
)

// advisedBy is placement on a node of its own, which n finds over the network,
// advising n as the one worker holding shop/prod and each handle given.
func advisedBy(t *testing.T, mn *taupeer.Mocknet, n *node, handles ...string) *placementtest.Placement {
	t.Helper()
	in := servicetest.New(t, mn)
	n.joins(in.ID())
	p := placementtest.Serve(t, in)
	servicetest.Meet(t, mn, n.host.Node, in.Node, placements.Protocol)
	here := placements.Advice{Candidates: []placements.Candidate{{Peer: n.host.ID(), Holds: true}}}
	for _, resource := range append(handles, placements.Deployment("shop", "prod")) {
		p.Set(service.Worker, resource, here)
	}
	return p
}

// askedIntact is what placement was asked during a run of step the network carried
// intact. A run it faulted is made again: one whose read of the project failed names
// only the deployment, as a callee in a deployment this node cannot read is named.
func askedIntact(t *testing.T, n *node, p *placementtest.Placement, handle string, step func()) []string {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		s := n.span()
		before := len(p.Asked())
		step()
		asked := p.Asked()[before:]
		if s.intact() {
			return asked
		}
		for _, resource := range asked {
			require.Contains(t, []string{handle, placements.Deployment("shop", "prod")}, resource)
		}
	}
	t.Fatal("no run was carried intact")
	return nil
}

func TestAChannelNamesTheFunctionServingItByItsHandle(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}}, WithRuntimes(&answering{name: "wasm", status: 200}), prebuilt())
	n.Manifests().Publish(t, manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t)})
	p := advisedBy(t, mn, n, checkoutHandle)

	asked := askedIntact(t, n, p, checkoutHandle, func() {
		got, err := dial(t.Context(), t, &channels{node: n.Service}, channelGrant(), []byte("x"))
		require.NoError(t, err)
		require.Equal(t, []byte("200"), got)
	})
	require.Contains(t, asked, checkoutHandle)
}

func TestAChannelServedOnAPortNamesTheServiceByItsHandle(t *testing.T) {
	mn := peertest.Net(t)
	n, grant := servingOnAPort(t, mn)
	p := advisedBy(t, mn, n, whoamiHandle)

	asked := askedIntact(t, n, p, whoamiHandle, func() { readToTheEnd(t, n, grant) })
	require.Contains(t, asked, whoamiHandle)
}

// A delivery, a stream's to its subscriber or a queue's to its consumer, names the
// workload it runs by its handle. One in a deployment this node cannot read names
// only the deployment, and the worker asked says what is missing.
func TestADeliveryNamesItsWorkloadByItsHandle(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}}, WithRuntimes(&answering{name: "wasm", status: 200}), prebuilt())
	n.Manifests().Publish(t, manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t)})
	p := advisedBy(t, mn, n, checkoutHandle)

	asked := askedIntact(t, n, p, checkoutHandle, func() {
		res, err := rpctest.Again(t, func() (*invoke.Response, error) {
			return placed{node: n.Service}.Invoke(t.Context(), workerTarget(), &invoke.Request{Method: "POST", Path: "/"})
		})
		require.NoError(t, err)
		require.Equal(t, 200, res.Status)
	})
	require.Contains(t, asked, checkoutHandle)

	before := len(p.Asked())
	ghost := specs.Address{Project: "ghost", Environment: "prod", Kind: specs.KindFunction, Name: "checkout"}
	require.Equal(t, ghost, n.calleeOf(t.Context(), ghost).Address)
	require.Empty(t, n.calleeOf(t.Context(), ghost).Handle, "a deployment nothing published has no resource to name")
	_, err := rpctest.Again(t, func() (*invoke.Response, error) {
		return placed{node: n.Service}.Invoke(t.Context(), ghost, &invoke.Request{Method: "POST", Path: "/"})
	})
	require.Error(t, err, "a deployment nothing published was run")
	asked = p.Asked()[before:]
	require.NotEmpty(t, asked)
	for _, resource := range asked {
		require.Equal(t, placements.Deployment("ghost", "prod"), resource)
	}
}

// A model served on a workload's port is dialled through placement, naming the
// workload by its handle.
func TestAModelServedOnAPortNamesItsWorkloadByItsHandle(t *testing.T) {
	mn := peertest.Net(t)
	n, _ := servingOnAPort(t, mn)
	p := advisedBy(t, mn, n, whoamiHandle)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	asked := askedIntact(t, n, p, whoamiHandle, func() {
		conn, err := rpctest.Again(t, func() (net.Conn, error) {
			return n.inferenceWorkers().Conn(ctx, specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindService, Name: "whoami"}, "http")
		})
		require.NoError(t, err)
		require.NoError(t, conn.Close())
	})
	require.Contains(t, asked, whoamiHandle)
}
