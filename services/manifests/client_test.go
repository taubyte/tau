package manifests

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/services/manifests/client"
)

func TestTheClientIsTheSameRegister(t *testing.T) {
	h := newHarness(t, NewMemStore())
	c := newSending(t, h)

	id, err := c.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("memory: 64MB")})
	require.NoError(t, err)

	p, err := c.Resolve(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, id, p.Object)
	require.Equal(t, uint64(1), p.Revision)

	compiled, err := c.Object(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, []byte("memory: 64MB"), compiled)
}

func TestEverySentinelSurvivesTheWire(t *testing.T) {
	h := newHarness(t, NewMemStore())
	c := newSending(t, h)

	_, err := c.Resolve(t.Context(), "shop", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished)

	_, err = c.Object(t.Context(), client.IDOf([]byte("never published")))
	require.ErrorIs(t, err, client.ErrNoObject, "and not ErrNotPublished, which shares its status code")

	_, err = c.Publish(t.Context(), client.Publication{Project: "", Environment: "prod", Revision: 1, Compiled: []byte("x")})
	require.ErrorIs(t, err, client.ErrNoProject)

	_, err = c.Publish(t.Context(), client.Publication{Project: "shop", Environment: "", Revision: 1, Compiled: []byte("x")})
	require.ErrorIs(t, err, client.ErrNoEnvironment)

	_, err = c.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: nil})
	require.ErrorIs(t, err, client.ErrEmptyObject)

	_, err = c.Publish(t.Context(), client.Publication{Project: "a/b", Environment: "prod", Revision: 1, Compiled: []byte("x")})
	require.ErrorIs(t, err, client.ErrSeparator)

	_, err = c.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("x"), Builds: map[string]string{"res": ""}})
	require.ErrorIs(t, err, client.ErrNoBuild)

	_, err = c.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 5, Compiled: []byte("x")})
	require.NoError(t, err)
	_, err = c.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("late")})
	require.ErrorIs(t, err, client.ErrStaleRevision)
}

func TestACorruptedPointerReachesTheClientAsOne(t *testing.T) {
	store := NewMemStore()
	h := newHarness(t, store)
	c := newSending(t, h)

	require.NoError(t, store.Put(t.Context(), pointersOf("shop", "prod")+"garbage", nil))

	_, err := c.Resolve(t.Context(), "shop", "prod")
	require.ErrorIs(t, err, client.ErrMalformedPointer)
}

func TestAStoreFailureIsNotASentinel(t *testing.T) {
	h := newHarness(t, brokenStore{NewMemStore()})
	c := newClient(t, h)

	_, err := c.Resolve(t.Context(), "shop", "prod")
	require.Error(t, err)
	require.NotErrorIs(t, err, client.ErrNotPublished)
	require.NotErrorIs(t, err, client.ErrMalformedPointer)
}

func TestANodeWithNoIDIsRefused(t *testing.T) {
	h := newHarness(t, NewMemStore())
	_, err := client.New(h.Caller).At("")
	require.Error(t, err)
}

func TestTheHostTableIsTheSameThroughTheClient(t *testing.T) {
	h := newHarness(t, NewMemStore())
	c := newSending(t, h)

	_, err := c.Publish(t.Context(), client.Publication{
		Project: "shop", Environment: "prod", Revision: 1,
		Compiled: []byte("compiled"), Hosts: []string{"shop.example.com"},
	})
	require.NoError(t, err)

	project, environment, err := c.ResolveHost(t.Context(), "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "shop", project)
	require.Equal(t, "prod", environment)

	_, _, err = c.ResolveHost(t.Context(), "nobody.example.com")
	require.ErrorIs(t, err, client.ErrNoHost)

	_, err = c.Publish(t.Context(), client.Publication{
		Project: "impostor", Environment: "prod", Revision: 1,
		Compiled: []byte("compiled"), Hosts: []string{"shop.example.com"},
	})
	require.ErrorIs(t, err, client.ErrHostClaimed)
}

func TestViewsCrossTheWire(t *testing.T) {
	h := newHarness(t, NewMemStore())
	c := newSending(t, h)

	_, err := c.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("whole"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("region-1")}, {Destination: "region-2", Compiled: []byte("{}")}}})
	require.NoError(t, err)

	v, err := c.ResolveView(t.Context(), "shop", "prod", "region-1")
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte("region-1")), v.Object)
	require.NotEmpty(t, v.Manifest)

	as, err := c.Assigned(t.Context(), "region-2")
	require.NoError(t, err)
	require.Len(t, as, 1)
	require.Equal(t, "shop", as[0].Project)
	require.Equal(t, client.IDOf([]byte("{}")), as[0].View.Object)

	_, err = c.ResolveView(t.Context(), "shop", "prod", "region-3")
	require.ErrorIs(t, err, client.ErrNoView)
	_, err = c.ResolveView(t.Context(), "shop", "staging", "region-1")
	require.ErrorIs(t, err, client.ErrNotPublished)
	_, err = c.ResolveView(t.Context(), "shop", "prod", "")
	require.ErrorIs(t, err, client.ErrNoDestination)
	_, err = c.Assigned(t.Context(), "")
	require.ErrorIs(t, err, client.ErrNoDestination)

	// cut for nobody is not uncut: no destination holds it
	_, err = c.Publish(t.Context(), client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("b"), Views: []client.View{}})
	require.NoError(t, err)
	_, err = c.ResolveView(t.Context(), "blog", "prod", "region-1")
	require.ErrorIs(t, err, client.ErrNoView)
	// and uncut is whole everywhere
	_, err = c.Publish(t.Context(), client.Publication{Project: "blog", Environment: "dev", Revision: 1, Compiled: []byte("b")})
	require.NoError(t, err)
	v, err = c.ResolveView(t.Context(), "blog", "dev", "region-1")
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte("b")), v.Object)
}

func TestTheManifestCrossesTheWire(t *testing.T) {
	h := newHarness(t, NewMemStore())
	c := newSending(t, h)

	_, _, err := c.Manifest(t.Context(), "shop", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished)

	pinned := map[string]string{"res": "c0ffee"}
	_, err = c.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("whole"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("region-1")}}, Builds: pinned})
	require.NoError(t, err)
	m, id, err := c.Manifest(t.Context(), "shop", "prod")
	require.NoError(t, err)
	local, localID, err := h.Service.reg.Manifest(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, local, m)
	require.Equal(t, localID, id)
	require.Equal(t, pinned, m.Builds)

	// WHAT EACH BUILT RESOURCE RUNS crosses with every read of the revision.
	p, err := c.Resolve(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, pinned, p.Builds)
	v, err := c.ResolveView(t.Context(), "shop", "prod", "region-1")
	require.NoError(t, err)
	require.Equal(t, pinned, v.Builds)
}

// EVERY REVISION KEPT crosses the wire, newest first, each with what it runs: what a
// rollback can go back to. The newest is the current one.
func TestTheRevisionsKeptCrossTheWire(t *testing.T) {
	h := newHarness(t, NewMemStore())
	c := newSending(t, h)

	_, err := c.Revisions(t.Context(), "shop", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished)
	_, err = h.Service.reg.Revisions(t.Context(), "", "prod")
	require.ErrorIs(t, err, client.ErrNoProject)
	_, err = h.Service.reg.Revisions(t.Context(), "shop", "")
	require.ErrorIs(t, err, client.ErrNoEnvironment)

	for i, commit := range []string{"c1", "c2"} {
		_, err = c.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: uint64(i + 1), Compiled: []byte(commit),
			Hosts: []string{"shop.example.com"}, Views: []client.View{{Destination: "region-1", Compiled: []byte("region-1 " + commit), Hosts: []string{"shop.example.com"}}},
			Builds: map[string]string{"res": commit}})
		require.NoError(t, err)
	}
	got, err := c.Revisions(t.Context(), "shop", "prod")
	require.NoError(t, err)
	local, err := h.Service.reg.Revisions(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, local, got)
	require.Len(t, got, 2)
	require.Equal(t, uint64(2), got[0].Manifest.Revision)
	require.Equal(t, map[string]string{"res": "c2"}, got[0].Manifest.Builds)
	require.Equal(t, uint64(1), got[1].Manifest.Revision)
	require.Equal(t, map[string]string{"res": "c1"}, got[1].Manifest.Builds)
	require.Equal(t, client.IDOf([]byte("c1")), got[1].Manifest.Object)

	m, id, err := c.Manifest(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, client.Revision{Manifest: m, ID: id}, got[0], "the newest is the current one")
}

func TestTheRegisterIsDialledAsItsReader(t *testing.T) {
	h := newHarness(t, NewMemStore())
	_, err := h.Service.Local().Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("v1"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("v1 region-1")}}})
	require.NoError(t, err)

	f := newSending(t, h)
	p, err := f.ResolveView(t.Context(), "shop", "prod", "region-1")
	require.NoError(t, err)
	doc, err := f.Object(t.Context(), p.Object)
	require.NoError(t, err)
	require.Equal(t, "v1 region-1", string(doc))
}
