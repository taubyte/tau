package instance

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"
	authService "github.com/taubyte/tau/services/auth"

	"github.com/taubyte/tau/services/builder"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/plm/descriptor"

	"github.com/taubyte/tau/pkg/containers"

	"connectrpc.com/connect"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/stats"
	"github.com/taubyte/tau/services/plm/jobs"
	"github.com/taubyte/tau/services/worker"
)

func TestANodeRunsPLMAndTheBuilderTogetherWhenItsConfigSaysSo(t *testing.T) {
	for _, shape := range [][]string{{service.PLM, service.Builder}, {service.PLM, service.Stats}, {service.Builder, service.Stats}} {
		_, err := Config{Services: shape}.withDefaults(shipped())
		require.NoError(t, err, "%v", shape)
	}
}

func TestTheDefaultShapeStarts(t *testing.T) {
	require.NotContains(t, handed(shipped()).running(), service.PLM)
	require.Contains(t, handed(shipped()).names(), service.Builder, "the builder is a service tau ships")
	require.Contains(t, handed(shipped()).running(), service.Auth, "auth is a service tau ships, started from the catalog")

	cfg, err := Config{}.withDefaults(shipped())
	require.NoError(t, err)
	require.Equal(t, handed(shipped()).running(), cfg.Services, "and every service tau ships but plm")
	require.NotContains(t, cfg.Services, service.PLM, "which listens where its config says, and has no default")
}

// What a service needs runs beside it, as each says of itself.
func TestAServiceNeedsWhatItCannotStartWithout(t *testing.T) {
	ships := handed(shipped())
	require.Equal(t, []string{service.CM}, ships.needs(service.Primitives))
	require.Equal(t, []string{service.CM}, ships.needs(service.Database))
	require.Equal(t, []string{service.CM}, ships.needs(service.PLM), "a build queue is a raft group")
	require.Empty(t, ships.needs(service.Builder), "a builder holds no state")
	require.Equal(t, []string{service.Stats}, ships.needs(service.DNS), "dns answers from the stats view")
	require.Equal(t, []string{service.Stats}, ships.needs(service.Gateway), "a gateway is placed from the stats view")
	require.Empty(t, ships.needs(service.CM))
	require.Empty(t, ships.needs("nothing"))

	cfg, err := Config{Services: []string{service.DNS}}.withDefaults(ships)
	require.NoError(t, err)
	require.Equal(t, []string{service.DNS, service.Stats}, cfg.Services, "a list naming dns alone runs stats beside it")
}

func TestANodeAdvertisesTheRolesItRuns(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Stats, service.Auth, service.Builder}})
	require.NoError(t, n.Start(t.Context()))

	serving := reported(t, nHas.stats, n, func(row stats.Node) bool { return slices.Contains(row.Serving, service.Builder) }).Serving
	require.Contains(t, serving, service.Auth)
	require.NotContains(t, serving, service.PLM)

	_, ok := service.Local[*authService.Service](n.HostOf(service.Auth), authService.Protocol)
	require.True(t, ok, "the node does not serve auth's protocol with the auth it runs")
	_, built := jobsOf(n)
	require.False(t, built, "a builder holds no queue")
	require.NotContains(t, n.Publics(), service.PLM, "and no plm routes are served")
}

func TestBuildHoldsTheQueueAndNotAuthsStore(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Stats, service.PLM}})
	require.NoError(t, n.Start(t.Context()))

	_, ok := service.Local[*authService.Service](n.HostOf(service.PLM), authService.Protocol)
	require.False(t, ok, "plm does not hold auth's store")
	_, built := jobsOf(n)
	require.True(t, built, "it holds the queue")
	require.Contains(t, n.Publics(), service.PLM, "its routes are on the node's HTTP, where a CLI reaches them")
}

// A PEER IS FOUND BY WHAT IT SERVES, through p2p discovery, on a node that runs no
// stats service at all.
func TestTheFinderFindsAPeerByWhatItServes(t *testing.T) {
	mn := peertest.Net(t)
	nodes, _ := fleet(t,
		mn, Config{Services: []string{service.Manifests}},
		Config{Services: []string{service.Keyring}},
	)
	holder, seeker := nodes[0], nodes[1]

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	from := seeker.finder.Find(manifests.Protocol)
	peers, err := from.Peers(ctx, 4)
	require.NoError(t, err)
	require.Equal(t, []libp2ppeer.ID{holder.Host().ID()}, peers)
	require.Same(t, from, seeker.finder.Find(manifests.Protocol), "one discovery per protocol")
}

func TestTheFinderGivesUp(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Keyring}})
	require.NoError(t, n.Start(t.Context()))

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	_, err := n.finder.Find(manifests.Protocol).Any(ctx)
	require.Error(t, err)
}

func TestABuilderWithNoContainerDaemon(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Stats, service.Builder}})
	require.NoError(t, n.Start(t.Context()))
	require.Contains(t, n.Services(), service.Builder, "it still runs, and still deploys configuration")
}

func TestABuilderWithADaemonThatIsNotOne(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{
		Services:  []string{service.Stats, service.Builder},
		Container: containers.Declared{Backend: "not-a-backend"},
	})
	require.ErrorIs(t, n.Start(t.Context()), containers.ErrUnknownBackend, "the node's one daemon is the build's")
}

func TestAWorkerReadsBuildsRecordsOnItsOwnNode(t *testing.T) {
	mn := peertest.Net(t)
	nodes, held := fleet(t,
		mn, Config{Services: []string{service.Manifests, service.Stats, service.PLM}},
		Config{Services: []string{service.Worker, service.Stats}},
	)
	compute := nodes[1]

	finds(t, compute, descriptor.Protocol)

	// NOTHING HAS BUILT THIS, read from the records this node holds, with no plm node
	// asked.
	_, err := held[1].worker.PLMArtifacts().Artifact(t.Context(), "shop", "prod", "function", "checkout")
	require.ErrorIs(t, err, worker.ErrNotBuilt)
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
	views := manifests.ViewsOn(n.HostOf(""))
	t.Cleanup(func() { views.Close() })
	p, err := views.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, manifests.IDOf([]byte("region-1")), p.Object, "and the view it reads")
}

func TestADevelopmentCloudsBuilderIsConfigured(t *testing.T) {
	mn := peertest.Net(t)
	dir := filepath.Join(t.TempDir(), "uploads")
	section := builder.Config{Uploads: dir, Mirror: "file://" + t.TempDir()}
	cfg := Config{Services: []string{service.Stats, service.Builder}, Sections: map[string]any{service.Builder: section}}
	n, _, _ := makeNode(t, mn, cfg)
	require.NoError(t, n.Start(t.Context()))
	require.Contains(t, n.Services(), service.Builder)
	require.DirExists(t, dir, "the uploads directory is the builder's to make")

	// A DIRECTORY IT CANNOT MAKE refuses the node, rather than a door that fails
	// on the first upload.
	file := filepath.Join(t.TempDir(), "a file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	section.Uploads = filepath.Join(file, "below")
	refused, _, _ := makeNode(t, mn, Config{Services: []string{service.Stats, service.Builder}, Sections: map[string]any{service.Builder: section}})
	require.ErrorContains(t, refused.Start(t.Context()), "uploads")
}

func TestANodeReadsItsOwnBuild(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Stats, service.PLM, service.Worker}})
	require.NoError(t, n.Start(t.Context()))
	built, ok := jobsOf(n)
	require.True(t, ok)
	require.NoError(t, built.WaitForLeader(t.Context()))

	_, err := nHas.worker.PLMArtifacts().Artifact(t.Context(), "shop", "prod", "function", "QmNothing")
	require.ErrorIs(t, err, worker.ErrNotBuilt)
	require.NotEqual(t, connect.CodeNotFound, connect.CodeOf(err), "a site missing its artifact is broken, not unknown")
	require.ErrorContains(t, err, "QmNothing")
}

// jobsOf is the build jobs this node runs, if it runs build.
func jobsOf(n *Instance) (jobs.Service, bool) {
	return service.Get[jobs.Service](&added{node: n})
}
