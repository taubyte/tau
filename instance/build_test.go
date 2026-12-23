package instance

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"
	authService "github.com/taubyte/tau/services/auth"

	"github.com/taubyte/tau/services/builder"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
	registry "github.com/taubyte/tau/services/registry/client"

	"github.com/taubyte/tau/pkg/containers"

	"connectrpc.com/connect"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"

	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/services/plm/jobs"
	"github.com/taubyte/tau/services/worker"
	"github.com/taubyte/tau/services/worker/engine"
)

func TestANodeRunsPLMAndTheBuilderTogetherWhenItsConfigSaysSo(t *testing.T) {
	for _, shape := range [][]string{{service.PLM, service.Builder}, {service.PLM}, {service.Builder}} {
		_, err := Config{Services: shape}.withDefaults(handed(shipped().Descriptors()))
		require.NoError(t, err, "%v", shape)
	}
}

func TestTheDefaultShapeStarts(t *testing.T) {
	require.NotContains(t, handed(shipped().Descriptors()).running(), service.PLM)
	require.Contains(t, handed(shipped().Descriptors()).names(), service.Builder, "the builder is a service tau ships")
	require.Contains(t, handed(shipped().Descriptors()).running(), service.Auth, "auth is a service tau ships, started from the catalog")

	cfg, err := Config{}.withDefaults(handed(shipped().Descriptors()))
	require.NoError(t, err)
	require.Equal(t, handed(shipped().Descriptors()).running(), cfg.Services, "and every service tau ships but plm")
	require.NotContains(t, cfg.Services, service.PLM, "which listens where its config says, and has no default")
}

func TestANodeAdvertisesTheRolesItRuns(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Auth, service.Builder}})
	require.NoError(t, n.Start(t.Context()))

	found(t, n, authService.Protocol)
	found(t, n, builderclient.Protocol)
	require.NotContains(t, discovery.Find(n.Node, plmclient.Protocol).Known(), n.ID(), "it runs no plm")

	_, ok := service.Local[*authService.Service](n.HostOf(service.Auth), authService.Protocol)
	require.True(t, ok, "the node does not serve auth's protocol with the auth it runs")
	_, built := jobsOf(n)
	require.False(t, built, "a builder holds no queue")
	require.NotContains(t, n.Publics(), service.PLM, "and no plm routes are served")
}

func TestBuildHoldsTheQueueAndNotAuthsStore(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.PLM}})
	require.NoError(t, n.Start(t.Context()))

	_, ok := service.Local[*authService.Service](n.HostOf(service.PLM), authService.Protocol)
	require.False(t, ok, "plm does not hold auth's store")
	_, built := jobsOf(n)
	require.True(t, built, "it holds the queue")
	require.Contains(t, n.Publics(), service.PLM, "its routes are on the node's HTTP, where a CLI reaches them")
}

// A PEER IS FOUND BY WHAT IT SERVES, through p2p discovery.
func TestTheFinderFindsAPeerByWhatItServes(t *testing.T) {
	mn := peertest.Net(t)
	nodes, _ := fleet(t,
		mn, Config{Services: []string{service.Manifests}},
		Config{Services: []string{service.Keyring}},
	)
	holder, seeker := nodes[0], nodes[1]

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	from := discovery.Find(seeker.Node, manifests.Protocol)
	peers, err := from.Peers(ctx, 4)
	require.NoError(t, err)
	require.Equal(t, []libp2ppeer.ID{holder.Host().ID()}, peers)
	require.Same(t, from, discovery.Find(seeker.Node, manifests.Protocol), "one discovery per protocol")
}

func TestTheFinderGivesUp(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Keyring}})
	require.NoError(t, n.Start(t.Context()))

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	_, err := discovery.Find(n.Node, manifests.Protocol).Any(ctx)
	require.Error(t, err)
}

func TestABuilderWithNoContainerDaemon(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Builder}})
	require.NoError(t, n.Start(t.Context()))
	require.Contains(t, n.Services(), service.Builder, "it still runs, and still deploys configuration")
}

func TestABuilderWithADaemonThatIsNotOne(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{
		Services:  []string{service.Builder},
		Container: containers.Declared{Backend: "not-a-backend"},
	})
	require.ErrorIs(t, n.Start(t.Context()), containers.ErrUnknownBackend, "the node's one daemon is the build's")
}

// A WORKER RUNS THE ARTIFACT ITS REVISION NAMES, read over the network from nodes of
// their own: the revision says which commit, and the registry where its build is kept.
// The build that published it is no node the worker knows.
func TestAWorkerRunsTheArtifactItsRevisionNames(t *testing.T) {
	mn := peertest.Net(t)
	nodes, held := fleet(t,
		mn, Config{Services: []string{service.Manifests}},
		Config{Services: []string{service.Worker}},
		Config{Services: []string{service.Keyring, service.CM, service.Registry}},
	)
	finds(t, nodes[1], manifests.Protocol)
	finds(t, nodes[1], registry.Protocol)

	built, err := registry.New(nodes[1].Node).Keep(t.Context(),
		registry.Identity{Project: "shop", Resource: "checkout", Commit: "c0ffee"}, strings.NewReader("built"))
	require.NoError(t, err)
	_, err = held[0].manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop"),
		Builds: map[string]string{"checkout": "c0ffee"},
	})
	require.NoError(t, err)

	views := manifests.New(nodes[1].Node).Views("")
	t.Cleanup(func() { views.Close() })
	artifacts := held[1].worker.Artifacts()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		p, err := views.Resolve(t.Context(), "shop", "prod")
		if !assert.NoError(c, err) {
			return
		}
		cid, err := artifacts.Artifact(t.Context(), engine.ArtifactOf("shop", p, "checkout"))
		assert.NoError(c, err)
		assert.Equal(c, built.CID, cid)
	}, 10*time.Second, 20*time.Millisecond, "the build published never reached the worker")
}

func TestTheRegionANodeReadsIsTheOneItsConfigNames(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Manifests}, Region: "region-1"})
	require.NoError(t, n.Start(ctx))
	require.Equal(t, "region-1", (&added{node: n}).Region(), "the region its services are told")

	_, err := nHas.manifests.Local().Publish(ctx, manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("whole"),
		Views: []manifests.View{{Destination: "region-1", Compiled: []byte("region-1")}, {Destination: schema.DefaultRegion, Compiled: []byte("default")}}})
	require.NoError(t, err)
	h := n.HostOf("")
	views := manifests.New(h.Peer()).Views(h.Region())
	t.Cleanup(func() { views.Close() })
	p, err := views.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, manifests.IDOf([]byte("region-1")), p.Object, "and the view it reads")
}

func TestADevelopmentCloudsBuilderIsConfigured(t *testing.T) {
	mn := peertest.Net(t)
	dir := filepath.Join(t.TempDir(), "uploads")
	section := builder.Config{Uploads: dir, Mirror: "file://" + t.TempDir()}
	cfg := Config{Services: []string{service.Builder}, Sections: map[string]any{service.Builder: section}}
	n, _, _ := makeNode(t, mn, cfg)
	require.NoError(t, n.Start(t.Context()))
	require.Contains(t, n.Services(), service.Builder)
	require.DirExists(t, dir, "the uploads directory is the builder's to make")

	// A DIRECTORY IT CANNOT MAKE refuses the node, rather than a door that fails
	// on the first upload.
	file := filepath.Join(t.TempDir(), "a file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	section.Uploads = filepath.Join(file, "below")
	refused, _, _ := makeNode(t, mn, Config{Services: []string{service.Builder}, Sections: map[string]any{service.Builder: section}})
	require.ErrorContains(t, refused.Start(t.Context()), "uploads")
}

func TestAResourceNothingBuiltIsABrokenSite(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Manifests, service.Worker}})
	require.NoError(t, n.Start(t.Context()))

	_, err := nHas.worker.Artifacts().Artifact(t.Context(), registry.Identity{Project: "0190f3a4-7c1e-7d2a-9b3c-000000000001", Resource: "QmNothing"})
	require.ErrorIs(t, err, worker.ErrNotBuilt)
	require.NotEqual(t, connect.CodeNotFound, connect.CodeOf(err), "a site missing its artifact is broken, not unknown")
	require.ErrorContains(t, err, "QmNothing")
}

// jobsOf is the build jobs this node runs, if it runs build.
func jobsOf(n *Instance) (jobs.Service, bool) {
	return service.Get[jobs.Service](&added{node: n})
}
