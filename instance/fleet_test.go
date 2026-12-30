package instance

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"
	placementService "github.com/taubyte/tau/services/placement/client"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/specs"
	database "github.com/taubyte/tau/services/database/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/worker"
	workers "github.com/taubyte/tau/services/worker/client"
)

// Two nodes test the composition: a node finding what it does not run, over real
// gossipsub, streams and clients.

// linkedPeers is n peers on mn, each gossiping with every other before any node is built.
func linkedPeers(t *testing.T, mn *peer.Mocknet, n int) []peer.Node {
	t.Helper()

	// Every peer gossips before it is connected: a pubsub stream is opened at start or
	// when identify reports gossip, and a late identify push is limited per subnet
	// (every mocknet peer shares one).
	peers := make([]peer.Node, n)
	for i := range n {
		peers[i] = mockPeer(t, mn)
	}
	require.NoError(t, mn.LinkAll())
	for i, a := range peers {
		for _, b := range peers[i+1:] {
			require.NoError(t, a.Host().Connect(t.Context(), libp2ppeer.AddrInfo{ID: b.ID(), Addrs: b.Host().Addrs()}))
		}
	}

	// Every stream is up before a node is built; building nodes would spend the identify
	// push budget.
	stalled := stallSince()
	for i, a := range peers {
		for j, b := range peers {
			if i == j {
				continue
			}
			require.Eventually(t, func() bool {
				return slices.Contains(a.Messaging().ListPeers(""), b.ID())
			}, 30*time.Second, 10*time.Millisecond, "node %d never opened a stream to node %d%s%s", i, j, gossipWith{a.Host()}, stalled)
		}
	}
	return peers
}

// fleet is n nodes on one mocknet, each told what to run.
func fleet(t *testing.T, mn *peer.Mocknet, configs ...Config) ([]*Instance, []*has) {
	t.Helper()
	peers := linkedPeers(t, mn, len(configs))

	out, held := make([]*Instance, len(configs)), make([]*has, len(configs))
	for i, cfg := range configs {
		cfg = loopbackDNS(cfg)

		held[i] = ships()
		n, err := New(peers[i], rootedIn(t, cfg, t.TempDir()), held[i], withKVDB(&memFactory{}), withRaft(raft.MockGroups{}))
		require.NoError(t, err)
		t.Cleanup(func() { n.Close() })

		require.NoError(t, n.Start(t.Context()))
		out[i] = n
	}
	return out, held
}

// finds waits until a node's discovery knows another node serving id: how a lookup
// finds a service, which never reads stats.
func finds(t *testing.T, watcher *Instance, id protocol.ID) {
	t.Helper()
	require.Eventually(t, func() bool {
		return len(discovery.Find(watcher.Node, id).Known()) > 0
	}, 30*time.Second, 100*time.Millisecond, "nothing serving %s was ever found", id)
}

func TestEveryNodeOfALargeFleetHasAStreamToEveryOther(t *testing.T) {
	mn := peertest.Net(t)
	configs := make([]Config, 16)
	for i := range configs {
		configs[i] = Config{Services: []string{service.Manifests}}
	}
	nodes, _ := fleet(t, mn, configs...)

	// A stream the network ends is opened again while the two stay connected, and a
	// cut pair is connected again once it ends, so each stream is there in the end.
	for i, from := range nodes {
		for j, to := range nodes {
			if i != j {
				require.Eventually(t, func() bool {
					return slices.Contains(from.Messaging().ListPeers(""), to.Host().ID())
				}, 30*time.Second, 10*time.Millisecond, "node %d has no stream to node %d%s", i, j, gossipWith{from.Host()})
			}
		}
	}
}

func TestAWorkerFindsARegisterOnAnotherNode(t *testing.T) {
	mn := peertest.Net(t)
	nodes, held := fleet(t,
		mn, Config{Services: []string{service.Manifests}},
		Config{Services: []string{service.Worker}},
	)
	_, compute := nodes[0], nodes[1]

	_, err := held[0].manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t),
	})
	require.NoError(t, err)

	finds(t, compute, manifests.Protocol)

	spec, err := rpctest.Again(t, func() (invoke.Spec, error) { return held[1].worker.Worker().Resolve(t.Context(), workerTarget()) })
	require.NoError(t, err)
	require.Equal(t, "oci", spec.Runtime)
	require.Equal(t, "ghcr.io/acme/checkout:1", spec.Artifact, "the image the project's package names")
}

func TestAGatewayReachesAWorkerOnAnotherNode(t *testing.T) {
	mn := peertest.Net(t)
	nodes, held := fleet(t,
		mn, Config{Services: []string{service.Manifests, service.Gateway, service.Placement}},
		Config{Services: []string{service.Worker}},
	)
	edge, compute := nodes[0], nodes[1]

	_, err := held[0].manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1,
		Compiled: compiled(t), Hosts: []string{"shop.example.com"},
	})
	require.NoError(t, err)

	finds(t, edge, workers.Protocol)
	finds(t, compute, manifests.Protocol)

	// The gateway's node has no worker of its own, so this can only have gone over
	// the swarm, to the worker placement names. It reaches the tier and stops there,
	// which is what this test's tier does.
	advice := placementService.New(edge.Node)
	reached, err := workers.New(edge.Node)
	require.NoError(t, err)
	t.Cleanup(func() {
		reached.Close()
		advice.Close()
	})

	// Placement names the worker once the worker has reported to it.
	var named []libp2ppeer.ID
	require.Eventually(t, func() bool {
		named, err = advice.Workers(t.Context(), "", "shop", "prod")
		return err == nil
	}, 30*time.Second, 50*time.Millisecond, "placement never named the worker")
	require.Equal(t, []libp2ppeer.ID{compute.ID()}, named)

	// A RUN THE NETWORK FAULTED may have failed before it asked the worker, so only a
	// run it carried intact says the worker was asked. A faulted run is made again
	// after a pause, which outlasts a cut.
	require.NoError(t, rpc.Retry{}.Do(t.Context(), func() error {
		before := mn.Faulted(edge.ID(), compute.ID())
		res, err := reached.Invoke(t.Context(), workers.Placed{Address: workerTarget(), Workers: named}, &invoke.Request{Method: "GET", Path: "/"})
		require.Error(t, err, "the tier starts nothing in this test")
		require.Nil(t, res)
		if mn.Faulted(edge.ID(), compute.ID()) != before {
			return fmt.Errorf("the network faulted the invoke: %w", err)
		}
		require.False(t, rpc.Unreached(err), "the worker placement named was reached and asked: %v", err)
		return nil
	}), "no invoke was carried with no fault between the gateway and the worker")
}

func TestAWarmWorkerIsAdvertised(t *testing.T) {
	mn := peertest.Net(t)
	nodes, held := fleet(t,
		mn, Config{Services: []string{service.Manifests, service.Placement}},
		Config{Services: []string{service.Worker}},
	)
	registry, compute := nodes[0], nodes[1]

	_, err := held[0].manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t),
	})
	require.NoError(t, err)
	finds(t, compute, manifests.Protocol)

	_, err = rpctest.Again(t, func() (invoke.Spec, error) { return held[1].worker.Worker().Resolve(t.Context(), workerTarget()) })
	require.NoError(t, err)

	// THE CLAIM REACHES PLACEMENT, on the other node, which routes the deployment to it.
	advice := placementService.New(registry.Node)
	t.Cleanup(func() { advice.Close() })
	require.Eventually(t, func() bool {
		cs, err := advice.Advise(t.Context(), service.Worker, placementService.Deployment("shop", "prod"))
		return err == nil && len(cs) > 0 && cs[0].Holds && cs[0].Peer == compute.ID()
	}, 30*time.Second, 100*time.Millisecond, "placement never heard the worker holds the deployment")
}

func TestOneNodeRunningEverythingNeedsNoStream(t *testing.T) {
	mn := peertest.Net(t)
	_, held := fleet(t, mn, Config{})

	_, err := held[0].manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t),
	})
	require.NoError(t, err)

	// A HOST CANNOT DIAL ITSELF, so a resolve that answers was answered by manifests
	// beside the worker, with no stream.
	_, err = held[0].worker.Worker().Resolve(t.Context(), workerTarget())
	require.NoError(t, err)
}

func TestABuiltResourceNothingHasBuiltIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Manifests, service.Worker, service.Keyring, service.Vault}})
	require.NoError(t, n.Start(t.Context()))

	_, err := nHas.manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: builtByThePlatform(t),
	})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := nHas.worker.Worker().Resolve(t.Context(), specs.Address{
			Project: "shop", Environment: "prod", Kind: "function", Name: "built",
		})
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, worker.ErrNotBuilt)
	case <-time.After(10 * time.Second):
		t.Fatal("it waited instead of refusing")
	}
}

// kvDatabaseID is a kv database one deployment declares.
const kvDatabaseID = "8746407d-ca47-8679-b1b1-2b8ac435f075"

// withKvDatabase is a compiled project holding one, so the service reads a real
// declaration rather than being told what it is.
func withKvDatabase(t testing.TB) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml":           projectYAML,
		"/database/sessions.yaml": "id: " + kvDatabaseID + "\nkv:\n    distributed:\n        consensus: crdt\n        size: 64MB\n",
	})
}

func TestADatabaseServiceIsReachableFromAnotherNode(t *testing.T) {
	mn := peertest.Net(t)
	nodes, held := fleet(t,
		mn, Config{Services: []string{service.Manifests, service.CM, service.Database}},
		Config{Services: []string{service.Worker}},
	)
	holder, caller := nodes[0], nodes[1]

	_, err := held[0].manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: withKvDatabase(t),
	})
	require.NoError(t, err)

	client, err := database.New(caller.Node).At(holder.Host().ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	kv, err := client.OpenKV(t.Context(), invoke.Grant{Handle: "shop/prod/" + kvDatabaseID})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return kv.Put(t.Context(), "session:1", []byte("alice")) == nil
	}, 30*time.Second, 100*time.Millisecond, "the database service was never reachable over the wire")

	value, err := rpctest.Again(t, func() ([]byte, error) { return kv.Get(t.Context(), "session:1") })
	require.NoError(t, err)
	require.Equal(t, []byte("alice"), value)
}
