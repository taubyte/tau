package worker

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/proto/codec"
	heldv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1/heldv1connect"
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
// permission is placement's answer to a provision.
type permission struct {
	allowed bool
	reason  string
}

func servePlacement(t *testing.T, mn *taupeer.Mocknet, n *node, p placementv1connect.PlacementServiceHandler) {
	t.Helper()
	in := servicetest.New(t, mn)
	n.joins(in.ID())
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
				answer, err := rpctest.Again(t, func() (permission, error) {
					allowed, reason, err := n.placement.Provision(t.Context(), engine.Descriptor.Name, deployment)
					return permission{allowed: allowed, reason: reason}, err
				})
				require.NoError(t, err, "the worker does not reach the placement that refuses")
				require.False(t, answer.allowed)
				require.Equal(t, "no room", answer.reason)
			}
			before := p.asks()
			require.Empty(t, n.Worker().Placements(), "the worker is not cold")

			res, err := rpctest.Again(t, func() (*invoke.Response, error) {
				return n.Worker().Invoke(t.Context(), workerTarget(), &invoke.Request{Method: "GET", Path: "/"})
			})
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

const (
	statelessID = "6eb53e54-da09-4a1c-af39-f5ab9c0d3274"
	statefulID  = "e20dd9ed-9388-4495-9cfe-cbf8a85a3880"
	mountedID   = "fd0cc22f-b952-4be9-91db-1ab358ca4528"
)

// statelessBeside is a project of two services on one image, the first mounting
// nothing and so stateless, the second mounting a volume and so stateful.
func statelessBeside(t testing.TB) []byte {
	t.Helper()
	const runs = "package: image\nports:\n    http:\n        number: 80\nexecution:\n    memory: 64MB\nscale:\n    min: 0\n    max: 1\n"
	return compiledFrom(t, map[string]string{
		"/project.yaml":       projectYAML,
		"/package/image.yaml": "id: " + imagePackageID + "\noci: {}\nsource:\n    image: traefik/whoami\n",
		"/volume/data.yaml":   "id: " + mountedID + "\nquota: 64MB\n",
		"/service/api.yaml":   "id: " + statelessID + "\n" + runs,
		"/service/db.yaml":    "id: " + statefulID + "\n" + runs + "volume:\n    data:\n        ops: [mount-ro]\n        path: /data\n",
	})
}

// A service mounting nothing is stateless: its first instance on a node starts
// without asking placement, where that of one mounting a volume, even only to read
// it, is refused. Placement's collector, asking the node over its held protocol, has
// the stateless one let go and the next report leave it out; the stateful one is
// kept.
//
// How often placement was asked about the stateful one is read off a first instance
// the network carried intact: one it failed is asked again, and one placement could
// not answer in time starts without its grant.
func TestAStatelessServiceStartsUnaskedAndIsReleasedWhenPlacementAsks(t *testing.T) {
	untilIntact(t, func(t *testing.T, mn *taupeer.Mocknet) bool {
		ctx := t.Context()
		n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}}, withoutTiers(), WithRuntimes(listening{}), prebuilt())
		n.Manifests().Publish(t, manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: statelessBeside(t)})
		p := &refusing{}
		servePlacement(t, mn, n, p)
		api := specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindService, Name: "api"}
		db := specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindService, Name: "db"}
		apiHandle, dbHandle := specs.Handle("shop", "prod", statelessID), specs.Handle("shop", "prod", statefulID)

		spec, err := rpctest.Again(t, func() (invoke.Spec, error) { return n.Worker().Resolve(ctx, api) })
		require.NoError(t, err)
		require.True(t, spec.Stateless, "a service mounting nothing was read as stateful")
		stands := map[string]bool{}
		for _, s := range readIntact(t, n, func() []engine.Scaled { return n.Worker().Services(ctx) }) {
			stands[s.Target.Name] = s.Stateless
		}
		require.Equal(t, map[string]bool{"api": true, "db": false}, stands, "what the standing loop reads of each service")
		conn, err := rpctest.Again(t, func() (net.Conn, error) { return n.Worker().Conn(ctx, api, "http") })
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		require.Empty(t, p.asks(), "a stateless service asked placement before it started")

		s := n.span()
		_, err = n.Worker().Conn(ctx, db, "http")
		for _, asked := range p.asks() {
			require.Equal(t, "worker "+dbHandle, asked)
		}
		if !s.intact() {
			if err != nil && !errors.Is(err, ErrRefused) {
				require.True(t, rpctest.SendAgain(err), "a first instance the network failed answered what no caller sends again: %s", err)
			}
			return false
		}
		require.ErrorIs(t, err, ErrRefused, "a stateful service started without placement's grant")
		require.Equal(t, []string{"worker " + dbHandle}, p.asks())

		stateful, err := rpctest.Again(t, func() (invoke.Spec, error) { return n.Worker().Resolve(ctx, db) })
		require.NoError(t, err)
		require.False(t, stateful.Stateless, "a service mounting a volume was read as stateless")
		require.NoError(t, n.pool.Stand(ctx, stateful))
		require.Contains(t, n.running.held(), apiHandle)
		require.Contains(t, n.running.held(), dbHandle)

		gc := servicetest.New(t, mn)
		servicetest.Meet(t, mn, gc.Node, n.host.Node, placements.HeldProtocol)
		rc, err := rpc.NewClient(gc.Host(), n.host.ID(), placements.HeldProtocol)
		require.NoError(t, err)
		t.Cleanup(rc.Close)
		held := heldv1connect.NewHeldServiceClient(rc.HTTP(), rc.URL(), codec.Option())
		release := func(resource string) (*connect.Response[heldv1.ReleaseResponse], error) {
			return rpctest.Again(t, func() (*connect.Response[heldv1.ReleaseResponse], error) {
				return held.Release(ctx, connect.NewRequest(&heldv1.ReleaseRequest{Service: engine.Descriptor.Name, Resource: resource}))
			})
		}

		res, err := release(apiHandle)
		require.NoError(t, err)
		var after []string
		for _, pl := range res.Msg.GetPlacements() {
			after = append(after, pl.GetResource())
		}
		require.NotContains(t, after, apiHandle, "the answer still names what was released")
		require.Contains(t, after, dbHandle)
		require.Zero(t, n.pool.Warm(spec), "the stateless service's instance was kept")

		_, err = release(dbHandle)
		require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "a stateful service was released: %v", err)
		require.Equal(t, 1, n.pool.Warm(stateful))
		return true
	})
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

	_, err := rpctest.Again(t, func() (*invoke.Response, error) {
		return n.Worker().Invoke(t.Context(), workerTarget(), &invoke.Request{})
	})
	require.NoError(t, err)

	var reported []string
	for _, p := range (reporting{n.worker, n.running}).Report().Placements {
		reported = append(reported, p.Resource)
	}
	checkout := specs.Handle("shop", "prod", "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8")
	require.ElementsMatch(t, []string{"shop/prod", checkout}, reported)
	require.Equal(t, []string{checkout}, n.Instances(), "the instance it holds, by handle")
	require.Nil(t, (&Service{}).Instances(), "a worker that never started holds none")
}
