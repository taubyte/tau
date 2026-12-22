package manifests

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/services/manifests/client"
)

func built(project, commit, cid string) client.Artifact {
	return client.Artifact{Project: project, Environment: "prod", Resource: "checkout", Commit: commit, Cid: cid}
}

func TestTheNewestBuildOfAResourceIsTheOneItRuns(t *testing.T) {
	clock := &clockAt{at: time.Unix(100, 0)}
	r, err := NewState(WithStore(NewMemStore()), WithClock(clock))
	require.NoError(t, err)

	_, err = r.ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.ErrorIs(t, err, client.ErrNotBuilt)

	require.NoError(t, r.PublishArtifact(ctx, built("shop", "c1", "bafyone")))
	clock.at = clock.at.Add(time.Second)
	require.NoError(t, r.PublishArtifact(ctx, built("shop", "c2", "bafytwo")))

	a, err := r.ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.NoError(t, err)
	require.Equal(t, built("shop", "c2", "bafytwo"), a)

	// An older commit that finishes building later is what was built last, and runs.
	clock.at = clock.at.Add(time.Second)
	require.NoError(t, r.PublishArtifact(ctx, built("shop", "c1", "bafyone")))
	a, err = r.ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.NoError(t, err)
	require.Equal(t, "c1", a.Commit)

	// Another resource, environment or project is another row.
	for _, other := range [][3]string{{"shop", "prod", "cart"}, {"shop", "staging", "checkout"}, {"blog", "prod", "checkout"}} {
		_, err := r.ResolveArtifact(ctx, other[0], other[1], other[2])
		require.ErrorIs(t, err, client.ErrNotBuilt, "%v", other)
	}
}

func TestABuildNamesWhatItBuilt(t *testing.T) {
	r, _ := newRegister(t)
	for name, c := range map[string]struct {
		a    client.Artifact
		want error
	}{
		"no project":         {client.Artifact{Environment: "prod", Resource: "r", Commit: "c", Cid: "x"}, client.ErrNoProject},
		"no environment":     {client.Artifact{Project: "shop", Resource: "r", Commit: "c", Cid: "x"}, client.ErrNoEnvironment},
		"no resource":        {client.Artifact{Project: "shop", Environment: "prod", Commit: "c", Cid: "x"}, client.ErrNoResource},
		"no commit":          {client.Artifact{Project: "shop", Environment: "prod", Resource: "r", Cid: "x"}, client.ErrNoBuild},
		"no cid":             {client.Artifact{Project: "shop", Environment: "prod", Resource: "r", Commit: "c"}, client.ErrNoBuild},
		"a separator in one": {client.Artifact{Project: "shop", Environment: "prod", Resource: "r", Commit: "c", Cid: "x/y"}, client.ErrSeparator},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, r.PublishArtifact(ctx, c.a), c.want)
		})
	}
	_, err := r.ResolveArtifact(ctx, "shop", "prod", "")
	require.ErrorIs(t, err, client.ErrNoResource)
}

func TestTwoBuildsPublishedAtOnceOnTwoNodesRunTheSameEverywhere(t *testing.T) {
	c := newLWW(2)
	a, _ := stateOn(t, c.nodes[0], 100)
	b, _ := stateOn(t, c.nodes[1], 100)

	// The same instant on both nodes: two rows, and the tie is broken by what the rows say.
	require.NoError(t, a.PublishArtifact(ctx, built("shop", "c1", "bafyone")))
	require.NoError(t, b.PublishArtifact(ctx, built("shop", "c2", "bafytwo")))
	c.merge(t)

	first, err := a.ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.NoError(t, err)
	second, err := b.ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.Equal(t, "c2", first.Commit)
	require.Len(t, keysUnder(t, c.nodes[0].MemStore, artifactsOf("shop", "prod", "checkout")), 2, "neither build overwrote the other")
}

func TestAPublishKeepsTheRegionsCountOfBuilds(t *testing.T) {
	clock := &clockAt{at: time.Unix(100, 0)}
	r, store := pruning(t, keeping{n: 2}, clock)
	for i, cid := range []string{"bafy1", "bafy2", "bafy3", "bafy4"} {
		clock.at = time.Unix(int64(100+i), 0)
		require.NoError(t, r.PublishArtifact(ctx, built("shop", "c", cid)))
	}
	require.Len(t, keysUnder(t, store, artifactsOf("shop", "prod", "checkout")), 2)
	a, err := r.ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.NoError(t, err)
	require.Equal(t, "bafy4", a.Cid)

	// A count that cannot be read prunes nothing and publishes all the same.
	r, store = pruning(t, keeping{err: errors.New("no region")}, clock)
	for i := range 3 {
		clock.at = time.Unix(int64(200+i), 0)
		require.NoError(t, r.PublishArtifact(ctx, built("shop", "c", "bafy")))
	}
	require.Len(t, keysUnder(t, store, artifactsOf("shop", "prod", "checkout")), 3)
}

func TestARowThatIsNoBuildIsLeftOut(t *testing.T) {
	r, store := newRegister(t)
	require.NoError(t, store.Put(ctx, artifactsOf("shop", "prod", "checkout")+"junk", nil))
	_, err := r.ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.ErrorIs(t, err, client.ErrNotBuilt)

	require.NoError(t, r.PublishArtifact(ctx, built("shop", "c", "bafy")))
	a, err := r.ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.NoError(t, err)
	require.Equal(t, "bafy", a.Cid)

	_, err = (&State{store: brokenStore{NewMemStore()}}).ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.ErrorIs(t, err, errUnreachable)
}

func TestAnArtifactDependsOnTheResourcesBuilds(t *testing.T) {
	r, _ := newRegister(t)
	read, d := r.Recorded()
	_, err := read.ResolveArtifact(ctx, "shop", "prod", "checkout")
	require.ErrorIs(t, err, client.ErrNotBuilt)
	require.True(t, d.Covers(artifactKey(built("shop", "c", "bafy"), 1)), "a build published later is a change it covers")
	require.False(t, d.Covers(artifactKey(client.Artifact{Project: "shop", Environment: "prod", Resource: "cart", Commit: "c", Cid: "bafy"}, 1)))
}

func TestABuildOverTheWire(t *testing.T) {
	h := newHarness(t, NewMemStore())
	c := newClient(t, h)

	_, err := c.ResolveArtifact(t.Context(), "shop", "prod", "checkout")
	require.ErrorIs(t, err, client.ErrNotBuilt, "the absence crosses as itself")
	require.ErrorIs(t, c.PublishArtifact(t.Context(), built("shop", "", "bafy")), client.ErrNoBuild)
	require.ErrorIs(t, c.PublishArtifact(t.Context(), client.Artifact{Project: "shop", Environment: "prod", Commit: "c", Cid: "x"}), client.ErrNoResource)

	require.NoError(t, c.PublishArtifact(t.Context(), built("shop", "c1", "bafyone")))
	a, err := c.ResolveArtifact(t.Context(), "shop", "prod", "checkout")
	require.NoError(t, err)
	require.Equal(t, built("shop", "c1", "bafyone"), a)

	broken := newHarness(t, brokenStore{NewMemStore()})
	_, err = newClient(t, broken).ResolveArtifact(t.Context(), "shop", "prod", "checkout")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestABuildIsKeptUntilAnotherIsPublished(t *testing.T) {
	mn := peertest.Net(t)
	services, reader := connected(t, mn, 1)
	v := viewsOf(t, reader, "")
	live(t, v, 1)

	_, err := v.Artifact(t.Context(), "shop", "prod", "checkout")
	require.ErrorIs(t, err, client.ErrNotBuilt)
	require.Equal(t, 1, v.Held().Artifacts, "the absence is kept")

	// The budget is an hour: only manifests' word can make the build visible.
	require.NoError(t, services[0].Local().PublishArtifact(t.Context(), built("shop", "c1", "bafyone")))
	require.Eventually(t, func() bool {
		a, err := v.Artifact(t.Context(), "shop", "prod", "checkout")
		return err == nil && a.Cid == "bafyone"
	}, 10*time.Second, 10*time.Millisecond)

	require.NoError(t, services[0].Local().PublishArtifact(t.Context(), built("shop", "c2", "bafytwo")))
	require.Eventually(t, func() bool {
		a, err := v.Artifact(t.Context(), "shop", "prod", "checkout")
		return err == nil && a.Cid == "bafytwo"
	}, 10*time.Second, 10*time.Millisecond)
}
