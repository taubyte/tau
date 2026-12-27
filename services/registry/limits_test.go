package registry

import (
	"bytes"
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/registry/client"
)

// keeping is a region of registry nodes holding each artifact once, an environment
// keeping versions builds of each resource within size bytes where its project does
// not say.
func keeping(versions int, size int64) cm.Region {
	r := holding(1, 1)
	r.ArtifactVersions, r.ArtifactSize = versions, size
	return r
}

// untidy is the registry's timing in a test whose builds are dropped by keeps alone:
// its periodic pass runs once, at the start.
var untidy = Timing{Repair: time.Hour, Keep: quick.Keep, Fetch: quick.Fetch, Verify: quick.Verify}

// said is a project's artifacts block; zero is a limit it does not write.
func said(versions, size int64) *pb.RootArtifacts {
	a := &pb.RootArtifacts{}
	if versions != 0 {
		a.Versions = &versions
	}
	if size != 0 {
		a.Size = &size
	}
	return a
}

// deployed is what one revision of an environment of shop runs: what its project
// says it keeps, the regions it runs in, and the commit each resource runs.
type deployed struct {
	environment string
	revision    uint64
	keeps       *pb.RootArtifacts
	regions     []string
	builds      map[string]string
}

// limits is what d declares of its environment, as a build for it sends with its keep.
func (d deployed) limits() client.Limits {
	l := client.Limits{Destinations: len(d.regions)}
	if d.keeps != nil {
		l.Versions, l.Size = d.keeps.Versions, d.keeps.Size
	}
	return l
}

// runs publishes d, as a build publishes what it compiled: shop, declaring its two
// resources as the packages answer and other.
func (c *cloud) runs(d deployed) {
	c.t.Helper()
	project := shop("").Project
	compiled, err := specs.Encode(&pb.Compiled{
		Object: &pb.Root{
			Id: project, Name: "shop", Artifacts: d.keeps,
			Environments: map[string]*pb.RootEnvironmentsEntry{d.environment: {Branches: []string{"main"}}},
		},
		Indexes: map[string]*pb.Strings{
			"projects/" + project + "/package/answer/links": {Values: []string{shop("").Resource}},
			"projects/" + project + "/package/other/links":  {Values: []string{other("").Resource}},
		},
	})
	require.NoError(c.t, err)
	p := manifests.Publication{Project: project, Environment: d.environment, Revision: d.revision, Compiled: compiled, Builds: d.builds}
	if d.regions != nil {
		p.Views = make([]manifests.View, 0, len(d.regions))
		for _, region := range d.regions {
			p.Views = append(p.Views, manifests.View{Destination: region, Compiled: compiled})
		}
	}
	c.published.Publish(c.t, p)
}

// other is shop's other resource, as prod built it at commit.
func other(commit string) client.Identity {
	id := shop(commit)
	id.Resource = "8c1d2e3f-4a5b-4c6d-9e7f-0a1b2c3d4e5f"
	return id
}

// kept waits until every node's index says whether id is kept.
func (c *cloud) kept(id client.Identity, want bool) {
	c.t.Helper()
	for i := range c.regs {
		require.EventuallyWithT(c.t, func(ct *assert.CollectT) {
			_, err := c.at(i).Resolve(c.t.Context(), id)
			if want {
				assert.NoError(ct, err)
			} else {
				assert.ErrorIs(ct, err, client.ErrNotFound)
			}
		}, 10*time.Second, 20*time.Millisecond, "node %d never agreed whether %v is kept", i, id)
	}
}

// PAST ITS COUNT, THE OLDEST BUILD OF A RESOURCE IS DROPPED by the keep of a newer
// one, its bytes let go once nothing names them, and a reader caching it is told. The
// count runs back from the build the deployment runs, and each resource counts its
// own.
func TestBeyondItsVersionsTheOldestBuildOfAResourceIsDropped(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 2, keeping(2, 0), untidy)
	x := c.discovered().Index()
	t.Cleanup(func() { x.Close() })

	first := c.keepOn(0, shop("c1"), content(41, 10))
	a, err := x.Resolve(ctx, shop("c1"))
	require.NoError(t, err)
	require.Equal(t, first.Artifact, a)
	c.keepOn(1, shop("c2"), content(42, 10))
	c.keepOn(0, shop("c3"), content(43, 10))
	c.keepOn(1, other("c1"), content(44, 10))
	c.keepOn(0, other("c2"), content(45, 10))
	c.runs(deployed{environment: "prod", revision: 1, builds: map[string]string{shop("").Resource: "c3", other("").Resource: "c2"}})
	c.kept(shop("c1"), true)

	c.keepOn(1, shop("c4"), content(46, 10))
	c.kept(shop("c1"), false)
	for _, id := range []client.Identity{shop("c2"), shop("c3"), shop("c4"), other("c1"), other("c2")} {
		c.kept(id, true)
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		_, err := x.Resolve(ctx, shop("c1"))
		assert.ErrorIs(ct, err, client.ErrNotFound)
	}, 10*time.Second, 20*time.Millisecond, "a reader caching what was dropped was never told")
	waitFor(t, func() bool { return len(c.holders(first.CID)) == 0 }, "the bytes nothing names were kept")
}

// A BUILD THE DEPLOYMENT HAS NOT REACHED IS KEPT, past any count: what is built is
// published after it is kept. Once a publish runs a later one it is counted, and the
// periodic pass drops it, though no keep came. A build a revision manifests keeps
// runs is never dropped, as a rollback publishes one of those. The count is the one
// the project says for the environment.
func TestABuildTheDeploymentHasNotReachedIsKept(t *testing.T) {
	c := newCloud(t, 1, keeping(1, 0), quick)
	c.keepOn(0, shop("c1"), content(51, 10))
	c.runs(deployed{environment: "prod", revision: 1, keeps: said(2, 0), builds: map[string]string{shop("").Resource: "c1"}})
	for i, commit := range []string{"c2", "c3", "c4"} {
		c.keepOn(0, shop(commit), content(52+uint64(i), 10))
	}
	for _, commit := range []string{"c1", "c2", "c3", "c4"} {
		c.kept(shop(commit), true)
	}

	c.runs(deployed{environment: "prod", revision: 2, keeps: said(2, 0), builds: map[string]string{shop("").Resource: "c4"}})
	c.kept(shop("c2"), false)
	for _, commit := range []string{"c1", "c3", "c4"} {
		c.kept(shop(commit), true)
	}

	// AN ENVIRONMENT THAT RUNS NOTHING keeps every build: none is older than what runs.
	for i, commit := range []string{"c1", "c2", "c3"} {
		c.keepOn(0, shopIn("staging", commit), content(56+uint64(i), 10))
	}
	c.kept(shopIn("staging", "c1"), true)
}

// A KEEP PAST ITS ENVIRONMENT'S SIZE IS REFUSED, naming what it would take, why, and
// the builds holding the room, and drops nothing. What an environment takes is its
// bytes times the copies the region keeps of each and the regions it runs in.
func TestAKeepPastItsEnvironmentsSizeIsRefusedAndDropsNothing(t *testing.T) {
	ctx := t.Context()
	region := keeping(10, 0)
	region.RegistryReplicas = 2
	c := newCloud(t, 1, region, quick)
	prod := deployed{environment: "prod", revision: 1, keeps: said(1, 4000), regions: []string{"region-1", "region-2"},
		builds: map[string]string{shop("").Resource: "c1"}}
	c.runs(prod)

	b := content(61, 600)
	k := c.keepAs(0, shop("c1"), prod.limits(), b)
	_, err := c.at(0).Keep(ctx, shop("c2"), prod.limits(), bytes.NewReader(content(62, 600)))
	require.ErrorIs(t, err, client.ErrOverSize)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	require.ErrorContains(t, err, "keeping package/answer at c2 would take "+shop("").Project+"/prod to 4KiB704B, past its 3KiB928B: "+
		"1KiB176B held, 2 copies, 2 regions; held by package/answer at c1 (600B, deployed)")
	c.kept(shop("c2"), false)
	c.kept(shop("c1"), true)
	require.Equal(t, b, c.read(c.at(0).Here(ctx, k.CID)))

	_, err = c.discovered().Keep(ctx, shop("c2"), prod.limits(), bytes.NewReader(content(62, 600)))
	require.ErrorIs(t, err, client.ErrOverSize, "the same refusal, through the client")

	undeclared := shop("c1")
	undeclared.Resource = "0b1c2d3e-4f5a-4b6c-8d7e-9f0a1b2c3d4e"
	_, err = c.at(0).Keep(ctx, undeclared, prod.limits(), bytes.NewReader(content(64, 600)))
	require.ErrorIs(t, err, client.ErrOverSize)
	require.ErrorContains(t, err, "keeping "+undeclared.Resource+" at c1", "a resource what runs does not declare is named by its id")

	c.keepAs(0, shop("c2"), prod.limits(), content(63, 400))
	c.kept(shop("c1"), true)
}

// A KEEP IS HELD TO WHAT ITS OWN BUILD'S REVISION DECLARES, whatever the environment
// runs: an environment's first build to the size its first revision declares, though
// nothing is published, and a build of a revision lowering the size to the lower one,
// though what runs says none. A revision raising it raises it for its own build, at
// once.
func TestAKeepIsHeldToTheLimitsItsOwnRevisionDeclares(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 2, keeping(10, 0), quick)
	first := deployed{environment: "prod", revision: 1, keeps: said(0, 500), builds: map[string]string{shop("").Resource: "c1"}}
	for i := range 2 {
		_, err := c.at(i).Keep(ctx, shop("c1"), first.limits(), bytes.NewReader(content(111, 600)))
		require.ErrorIs(t, err, client.ErrOverSize, "an environment's first build, kept on node %d", i)
		require.ErrorContains(t, err, "past its 500B: 600B held, 1 copies, 1 regions")
	}
	c.kept(shop("c1"), false)

	unsaid := deployed{environment: "prod", revision: 1, builds: map[string]string{shop("").Resource: "c1"}}
	c.keepAs(0, shop("c1"), unsaid.limits(), content(111, 600))
	c.runs(unsaid)

	lowered := deployed{environment: "prod", revision: 2, keeps: said(0, 1000), regions: []string{"region-1", "region-2"},
		builds: map[string]string{shop("").Resource: "c2"}}
	_, err := c.at(0).Keep(ctx, shop("c2"), lowered.limits(), bytes.NewReader(content(112, 300)))
	require.ErrorIs(t, err, client.ErrOverSize, "a build of a revision lowering the size")
	require.ErrorContains(t, err, "past its 1000B: 900B held, 1 copies, 2 regions; held by package/answer at c1 (600B, deployed)")
	c.kept(shop("c2"), false)

	raised := lowered
	raised.keeps = said(0, 2000)
	c.keepAs(0, shop("c2"), raised.limits(), content(112, 300))
	c.kept(shop("c2"), true)
	c.kept(shop("c1"), true)
}

// THE PERIODIC PASS DROPS ONLY WHAT IT READ: a pass that cannot read says so and
// drops nothing, and the next one drops what the count no longer keeps.
func TestAPassThatCannotReadDropsNothing(t *testing.T) {
	c := newCloud(t, 1, keeping(1, 0), untidy)
	require.Equal(t, client.Descriptor, c.regs[0].Descriptor())
	c.keepOn(0, shop("c1"), content(121, 10))
	c.keepOn(0, shop("c2"), content(122, 10))
	c.runs(deployed{environment: "prod", revision: 1, builds: map[string]string{shop("").Resource: "c2"}})

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, c.regs[0].tidy(gone))
	c.kept(shop("c1"), true)

	require.NoError(t, c.regs[0].tidy(t.Context()))
	c.kept(shop("c1"), false)
	c.kept(shop("c2"), true)
}

// WHAT THE COUNT DROPS MAKES ROOM: a keep is held to the size once the builds past
// the count are gone. Every resource of the environment counts toward it, and one
// the deployment runs no build of keeps all of its own.
func TestWhatTheCountDropsMakesRoomForAKeep(t *testing.T) {
	c := newCloud(t, 1, keeping(2, 3500), untidy)
	for i, commit := range []string{"c1", "c2", "c3"} {
		c.keepOn(0, shop(commit), content(71+uint64(i), 1000))
	}
	c.runs(deployed{environment: "prod", revision: 1, builds: map[string]string{shop("").Resource: "c3"}})
	c.keepOn(0, shop("c4"), content(74, 1000))
	c.kept(shop("c1"), false)

	_, err := c.at(0).Keep(t.Context(), other("c1"), client.Limits{}, bytes.NewReader(content(75, 1000)))
	require.ErrorIs(t, err, client.ErrOverSize, "another resource's build counts in its environment")
	require.ErrorContains(t, err, "held by package/answer at c2 (1000B), package/answer at c3 (1000B, deployed), package/answer at c4 (1000B)")
	c.kept(shop("c2"), true)
}

// BYTES TWO ARTIFACTS OF AN ENVIRONMENT NAME COUNT ONCE, as they are kept once.
// Another environment's size is its own, and its refusal lets go of nothing this
// node holds for another artifact.
func TestBytesAnEnvironmentKeepsTwiceCountOnce(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, keeping(10, 1000), quick)
	b := content(81, 600)
	k := c.keepOn(0, shop("c1"), b)
	require.Equal(t, k.CID, c.keepOn(0, shop("c2"), b).CID)
	c.keepOn(0, other("c1"), b)

	staging := deployed{environment: "staging", revision: 1, keeps: said(0, 100)}
	c.runs(staging)
	_, err := c.at(0).Keep(ctx, shopIn("staging", "c1"), staging.limits(), bytes.NewReader(b))
	require.ErrorIs(t, err, client.ErrOverSize)
	require.ErrorContains(t, err, "held by nothing else")
	require.NoError(t, c.regs[0].sweep(ctx))
	require.Equal(t, b, c.read(c.at(0).Here(ctx, k.CID)), "what prod names is still held here")
}

// A REGION THAT SETS NO LIMIT drops nothing and refuses nothing for it.
func TestARegionSettingNoLimitKeepsEverything(t *testing.T) {
	c := newCloud(t, 1, keeping(0, 0), quick)
	for i, commit := range []string{"c1", "c2", "c3"} {
		c.keepOn(0, shop(commit), content(91+uint64(i), 2000))
	}
	c.runs(deployed{environment: "prod", revision: 1, builds: map[string]string{shop("").Resource: "c3"}})
	c.keepOn(0, shop("c4"), content(94, 2000))
	c.kept(shop("c1"), true)
}

// WHAT A DEPLOYMENT RUNS UNREAD, a keep is not recorded: an object that is not a
// compiled project is refused, and manifests out of reach is one to try again. The
// periodic pass drops nothing of an environment it cannot read.
func TestAKeepWhoseDeploymentCannotBeReadIsNotRecorded(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, keeping(1, 0), untidy)
	c.keepOn(0, shop("c0"), content(100, 10))
	c.keepOn(0, shop("c00"), content(99, 10))
	c.published.Publish(t, manifests.Publication{Project: shop("").Project, Environment: "prod", Revision: 1, Compiled: []byte("not a project")})
	_, err := c.at(0).Keep(ctx, shop("c1"), client.Limits{}, bytes.NewReader(content(101, 10)))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, "what "+shop("").Project+"/prod runs")
	c.kept(shop("c1"), false)
	require.ErrorContains(t, c.regs[0].tidy(ctx), "what "+shop("").Project+"/prod runs")
	c.kept(shop("c0"), true)
	c.kept(shop("c00"), true)

	rpc.SetRetry(c.regs[0].h.Peer(), rpc.Retry{For: 300 * time.Millisecond})
	c.deploys.Close()
	_, err = c.at(0).Keep(ctx, shopIn("staging", "c1"), client.Limits{}, bytes.NewReader(content(102, 10)))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	c.kept(shopIn("staging", "c1"), false)
}
