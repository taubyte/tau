package registry

import (
	"bytes"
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

// runs publishes d, as a build publishes what it compiled.
func (c *cloud) runs(d deployed) {
	c.t.Helper()
	compiled, err := specs.Encode(&pb.Compiled{Object: &pb.Root{
		Id: shop("").Project, Name: "shop", Artifacts: d.keeps,
		Environments: map[string]*pb.RootEnvironmentsEntry{d.environment: {Branches: []string{"main"}}},
	}})
	require.NoError(c.t, err)
	p := manifests.Publication{Project: shop("").Project, Environment: d.environment, Revision: d.revision, Compiled: compiled, Builds: d.builds}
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

// PAST ITS COUNT, THE OLDEST BUILD OF A RESOURCE IS DROPPED, its bytes let go once
// nothing names them, and a reader caching it is told. Each resource counts its own.
func TestBeyondItsVersionsTheOldestBuildOfAResourceIsDropped(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 2, keeping(2, 0), quick)
	x := c.discovered().Index()
	t.Cleanup(func() { x.Close() })

	first := c.keepOn(0, shop("c1"), content(41, 10))
	a, err := x.Resolve(ctx, shop("c1"))
	require.NoError(t, err)
	require.Equal(t, first.Artifact, a)
	c.keepOn(1, shop("c2"), content(42, 10))
	c.keepOn(0, other("c1"), content(43, 10))
	c.keepOn(1, other("c2"), content(44, 10))
	c.kept(shop("c1"), true)

	c.keepOn(0, shop("c3"), content(45, 10))
	c.kept(shop("c1"), false)
	for _, id := range []client.Identity{shop("c2"), shop("c3"), other("c1"), other("c2")} {
		c.kept(id, true)
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		_, err := x.Resolve(ctx, shop("c1"))
		assert.ErrorIs(ct, err, client.ErrNotFound)
	}, 10*time.Second, 20*time.Millisecond, "a reader caching what was dropped was never told")
	waitFor(t, func() bool { return len(c.holders(first.CID)) == 0 }, "the bytes nothing names were kept")
}

// WHAT A DEPLOYMENT RUNS IS NEVER DROPPED, however old, and the count its project
// says for the environment is the one kept to. Another environment keeps to its own.
func TestWhatADeploymentRunsIsNeverDropped(t *testing.T) {
	c := newCloud(t, 1, keeping(10, 0), quick)
	c.keepOn(0, shop("c1"), content(51, 10))
	c.runs(deployed{environment: "prod", revision: 1, keeps: said(1, 0), builds: map[string]string{shop("").Resource: "c1"}})

	c.keepOn(0, shop("c2"), content(52, 10))
	c.kept(shop("c1"), true)
	c.kept(shop("c2"), true)

	c.keepOn(0, shop("c3"), content(53, 10))
	c.kept(shop("c2"), false)
	c.kept(shop("c1"), true)
	c.kept(shop("c3"), true)

	for i, commit := range []string{"c1", "c2", "c3"} {
		c.keepOn(0, shopIn("staging", commit), content(54+uint64(i), 10))
	}
	c.kept(shopIn("staging", "c1"), true)
}

// A KEEP PAST ITS ENVIRONMENT'S SIZE IS REFUSED, naming what it would take and why,
// and drops nothing. What an environment takes is its bytes times the copies the
// region keeps of each and the regions it runs in.
func TestAKeepPastItsEnvironmentsSizeIsRefusedAndDropsNothing(t *testing.T) {
	ctx := t.Context()
	region := keeping(10, 0)
	region.RegistryReplicas = 2
	c := newCloud(t, 1, region, quick)
	c.runs(deployed{environment: "prod", revision: 1, keeps: said(1, 4000), regions: []string{"region-1", "region-2"},
		builds: map[string]string{shop("").Resource: "c1"}})

	b := content(61, 600)
	k := c.keepOn(0, shop("c1"), b)
	_, err := c.at(0).Keep(ctx, shop("c2"), bytes.NewReader(content(62, 600)))
	require.ErrorIs(t, err, client.ErrOverSize)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	require.ErrorContains(t, err, "keeping "+shop("").Resource+" at c2 would take "+shop("").Project+"/prod to 4KiB704B, past its 3KiB928B: 1KiB176B held, 2 copies, 2 regions")
	c.kept(shop("c2"), false)
	c.kept(shop("c1"), true)
	require.Equal(t, b, c.read(c.at(0).Here(ctx, k.CID)))

	_, err = c.discovered().Keep(ctx, shop("c2"), bytes.NewReader(content(62, 600)))
	require.ErrorIs(t, err, client.ErrOverSize, "the same refusal, through the client")

	c.keepOn(0, shop("c2"), content(63, 400))
	c.kept(shop("c1"), true)
}

// WHAT THE COUNT DROPS MAKES ROOM: a keep is held to the size once the builds past
// the count are gone, and every resource of the environment counts toward it.
func TestWhatTheCountDropsMakesRoomForAKeep(t *testing.T) {
	c := newCloud(t, 1, keeping(1, 3000), quick)
	c.keepOn(0, shop("c1"), content(71, 2000))
	c.keepOn(0, shop("c2"), content(72, 2000))
	c.kept(shop("c1"), false)

	_, err := c.at(0).Keep(t.Context(), other("c1"), bytes.NewReader(content(73, 2000)))
	require.ErrorIs(t, err, client.ErrOverSize, "another resource's build counts in its environment")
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

	c.runs(deployed{environment: "staging", revision: 1, keeps: said(0, 100)})
	_, err := c.at(0).Keep(ctx, shopIn("staging", "c1"), bytes.NewReader(b))
	require.ErrorIs(t, err, client.ErrOverSize)
	require.NoError(t, c.regs[0].sweep(ctx))
	require.Equal(t, b, c.read(c.at(0).Here(ctx, k.CID)), "what prod names is still held here")
}

// A REGION THAT SETS NO LIMIT drops nothing and refuses nothing for it.
func TestARegionSettingNoLimitKeepsEverything(t *testing.T) {
	c := newCloud(t, 1, keeping(0, 0), quick)
	for i, commit := range []string{"c1", "c2", "c3"} {
		c.keepOn(0, shop(commit), content(91+uint64(i), 2000))
	}
	c.kept(shop("c1"), true)
}

// WHAT A DEPLOYMENT RUNS UNREAD, a keep is not recorded: an object that is not a
// compiled project is refused, and manifests out of reach is one to try again.
func TestAKeepWhoseDeploymentCannotBeReadIsNotRecorded(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, keeping(1, 0), quick)
	c.published.Publish(t, manifests.Publication{Project: shop("").Project, Environment: "prod", Revision: 1, Compiled: []byte("not a project")})
	_, err := c.at(0).Keep(ctx, shop("c1"), bytes.NewReader(content(101, 10)))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, "what "+shop("").Project+"/prod runs")
	c.kept(shop("c1"), false)

	rpc.SetRetry(c.regs[0].h.Peer(), rpc.Retry{For: 300 * time.Millisecond})
	c.deploys.Close()
	_, err = c.at(0).Keep(ctx, shopIn("staging", "c1"), bytes.NewReader(content(102, 10)))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	c.kept(shopIn("staging", "c1"), false)
}
