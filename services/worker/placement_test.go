package worker

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/proto/codec"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// asked is placement answering a worker's ask as told, keeping what it was asked.
type asked struct {
	mu      sync.Mutex
	allowed bool
	err     error
	of      []string
}

func (a *asked) Provision(_ context.Context, service, resource string) (bool, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.of = append(a.of, service+" "+resource)
	return a.allowed, "no room", a.err
}

// refusing is placement on the network refusing every instance a node asks to
// start, keeping what it was asked.
type refusing struct {
	placementv1connect.UnimplementedPlacementServiceHandler

	mu sync.Mutex
	of []string
}

func (r *refusing) Provision(_ context.Context, req *connect.Request[placementv1.ProvisionRequest]) (*connect.Response[placementv1.ProvisionResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.of = append(r.of, req.Msg.GetService()+" "+req.Msg.GetResource())
	return connect.NewResponse(&placementv1.ProvisionResponse{Reason: "no room"}), nil
}

func (r *refusing) asks() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.of...)
}

// servePlacement runs p as placement on a node of its own, which n's worker finds.
func servePlacement(t *testing.T, mn *taupeer.Mocknet, n *node, p placementv1connect.PlacementServiceHandler) {
	t.Helper()
	in := servicetest.New(t, mn)
	mux := http.NewServeMux()
	mux.Handle(placementv1connect.NewPlacementServiceHandler(p, codec.Option()))
	srv, err := rpc.Listen(t.Context(), in.Host(), placements.Protocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
	servicetest.Meet(t, mn, n.host.Node, in.Node, placements.Protocol)
}

// A worker serves a function's first request on a deployment it does not hold
// without asking placement, whether placement would refuse it or cannot be reached,
// and the report after it names the deployment and the function it holds an instance of.
func TestAColdWorkerServesAFunctionWithoutAskingPlacement(t *testing.T) {
	for name, reachable := range map[string]bool{"refusing": true, "out of reach": false} {
		t.Run(name, func(t *testing.T) {
			mn := peertest.Net(t)
			answers := &answering{name: "wasm", status: 200}
			n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}}, WithRuntimes(answers), prebuilt())
			n.Manifests().Publish(t, manifests.Publication{
				Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t),
			})
			deployment := placements.Deployment("shop", "prod")

			p := &refusing{}
			if reachable {
				servePlacement(t, mn, n, p)
				allowed, reason, err := n.placement.Provision(t.Context(), engine.Descriptor.Name, deployment)
				require.NoError(t, err, "the worker does not reach the placement that refuses")
				require.False(t, allowed)
				require.Equal(t, "no room", reason)
			}
			before := p.asks()
			require.Empty(t, n.Worker().Placements(), "the worker is not cold")

			res, err := n.Worker().Invoke(t.Context(), workerTarget(), &invoke.Request{Method: "GET", Path: "/"})
			require.NoError(t, err)
			require.Equal(t, 200, res.Status)
			require.Len(t, answers.seen(), 1)
			require.Equal(t, before, p.asks(), "the cold load asked placement")
			require.Equal(t, []string{deployment}, n.Placements())

			got := reporting{n.worker, n.running}.Report()
			require.Equal(t, []placements.Placement{{Resource: deployment}, {Resource: specs.Handle("shop", "prod", "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8")}}, got.Placements)
		})
	}
}

// The worker tells placement its room and the deployments it holds, none until a
// request loads one.
func TestTheWorkerReportsWhatItHolds(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}}, prebuilt())
	got := reporting{n.worker, n.running}.Report()
	require.Equal(t, 1.0, got.Room)
	require.Zero(t, got.Handling)
	require.Empty(t, got.Placements)

	bare, _, _ := makeNode(t, mn, Config{Services: []string{Manifests}})
	require.Nil(t, bare.Placements(), "a node running no worker holds something")
}

// A function the worker ran is reported by its handle beside its deployment while its
// instance lives: what a caller placement advises about the function is sent by.
func TestTheWorkerReportsAFunctionItHoldsAnInstanceOf(t *testing.T) {
	n, _, _ := makeNode(t, peertest.Net(t), Config{Services: []string{Manifests, Worker}},
		WithRuntimes(&answering{name: "wasm", status: 200}), prebuilt())
	n.Manifests().Publish(t, manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t)})

	_, err := n.Worker().Invoke(t.Context(), workerTarget(), &invoke.Request{})
	require.NoError(t, err)

	var reported []string
	for _, p := range (reporting{n.worker, n.running}).Report().Placements {
		reported = append(reported, p.Resource)
	}
	require.ElementsMatch(t, []string{"shop/prod", specs.Handle("shop", "prod", "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8")}, reported)
}
