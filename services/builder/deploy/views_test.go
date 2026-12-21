package deploy_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/builder/deploy"
	manifestsService "github.com/taubyte/tau/services/manifests"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

const (
	viewProject = "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n"
	cacheA      = "968fc9c9-4c6b-8092-945d-a87bcf308147"
	cacheB      = "37c18838-b32f-802e-bdc4-d5fdf1c17ed0"
	fnID        = "8d549006-918a-8c67-b9d7-597d6b1375f6"
)

func cacheDoc(id, block string) string {
	return "id: " + id + "\nsize: 1MB\nconsensus: crdt\n" + block
}

func configDir(t *testing.T, docs map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for path, body := range docs {
		full := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
	return dir
}

// heldIn is the ids of every cache the view a region reads holds.
func heldIn(t *testing.T, r *manifestsService.State, region string) []string {
	t.Helper()
	v, err := r.ResolveView(t.Context(), shopID, "prod", region)
	require.NoError(t, err)
	body, err := r.Object(t.Context(), v.Object)
	require.NoError(t, err)
	c := new(pb.Compiled)
	require.NoError(t, c.UnmarshalVT(body))
	return cachesIn(c.GetObject())
}

// cacheHolder is a scope of a compiled project: the root, or a namespace.
type cacheHolder interface {
	GetCache() map[string]*pb.Cache
	GetNamespace() map[string]*pb.Namespace
}

func cachesIn(scope cacheHolder) []string {
	out := slices.Collect(maps.Keys(scope.GetCache()))
	for _, ns := range scope.GetNamespace() {
		out = append(out, cachesIn(ns)...)
	}
	return out
}

func TestADeployPublishesOneViewPerRegion(t *testing.T) {
	r := registry(t)
	co := &checkout{dir: configDir(t, map[string]string{
		"project.yaml":              viewProject,
		"namespace/eu/meta.yaml":    "id: f9613ba3-c19c-856b-adf6-74f5a8f900d1\nregions:\n    in: [region-1]\n",
		"namespace/us/meta.yaml":    "id: e9c478a4-b594-8271-aab8-62fb8a057379\nregions:\n    in: [region-2]\n",
		"namespace/eu/cache/a.yaml": cacheDoc(cacheA, ""),
		"namespace/us/cache/b.yaml": cacheDoc(cacheB, ""),
	})}
	var log out
	require.NoError(t, pushed(t.Context(), builder(t, co, r, deploy.WithRegions(schema.Preview("region-1", "region-2"))), work(), &log))
	require.Contains(t, log.String(), "prod in region-1: 1 resources")
	require.Equal(t, []string{cacheA}, heldIn(t, r, "region-1"))
	require.Equal(t, []string{cacheB}, heldIn(t, r, "region-2"))
	_, err := r.ResolveView(t.Context(), shopID, "prod", "region-3")
	require.ErrorIs(t, err, manifests.ErrNoView)

	as, err := r.Assigned(t.Context(), "region-2")
	require.NoError(t, err)
	require.Len(t, as, 1)

	// THE SAME PUSH AGAIN publishes nothing…
	log = out{}
	require.NoError(t, pushed(t.Context(), builder(t, co, r, deploy.WithRegions(schema.Preview("region-1", "region-2"))), work(), &log))
	require.Contains(t, log.String(), "unchanged at revision 1")

	// …and a cloud that serves one more region does, with an empty view for it.
	log = out{}
	require.NoError(t, pushed(t.Context(), builder(t, co, r, deploy.WithRegions(schema.Preview("region-1", "region-2", "region-3"))), work(), &log))
	require.Contains(t, log.String(), "published as revision 2")
	require.Contains(t, log.String(), "prod in region-3: nothing placed")
	require.Empty(t, heldIn(t, r, "region-3"))

	// A RESOURCE REMOVED IS GONE FROM ITS REGION'S VIEW, which is told so by an empty one.
	require.NoError(t, os.Remove(filepath.Join(co.dir, "namespace/us/cache/b.yaml")))
	log = out{}
	require.NoError(t, pushed(t.Context(), builder(t, co, r, deploy.WithRegions(schema.Preview("region-1", "region-2", "region-3"))), work(), &log))
	require.Contains(t, log.String(), "prod in region-2: nothing placed")
	require.Empty(t, heldIn(t, r, "region-2"))
	as, err = r.Assigned(t.Context(), "region-2")
	require.NoError(t, err)
	require.EqualValues(t, 3, as[0].View.Revision)
}

func TestADeployReachingAcrossRegionsIsRefused(t *testing.T) {
	r := registry(t)
	co := &checkout{dir: configDir(t, map[string]string{
		"project.yaml":              viewProject,
		"namespace/eu/meta.yaml":    "id: f9613ba3-c19c-856b-adf6-74f5a8f900d1\nregions:\n    in: [region-1]\n",
		"namespace/us/meta.yaml":    "id: e9c478a4-b594-8271-aab8-62fb8a057379\nregions:\n    in: [region-2]\n",
		"namespace/eu/cache/a.yaml": cacheDoc(cacheA, ""),
		"package/f-code.yaml":       "id: 66bb8f83-5fe1-8141-a29d-eaccab18ae0b\nwasm: {}\n",
		"namespace/us/function/f.yaml": "id: " + fnID + "\npackage: /f-code\n" +
			"execution:\n    call: handle\n    timeout: 15s\n    memory: 32MiB\ncache:\n    a:\n        name: /eu/a\n        ops: [get]\n",
	})}
	var log out
	err := pushed(t.Context(), builder(t, co, r, deploy.WithRegions(schema.Preview("region-1", "region-2"))), work(), &log)
	require.ErrorIs(t, err, deploy.ErrBroken)
	require.ErrorContains(t, err, `function/f in us: reaches cache/a, which does not run in "region-2" where this does`)
	_, err = r.Resolve(t.Context(), shopID, "prod")
	require.ErrorIs(t, err, manifests.ErrNotPublished)
}

func TestADroppedRegionStopsResolving(t *testing.T) {
	r := registry(t)
	co := &checkout{dir: configDir(t, map[string]string{
		"project.yaml": viewProject,
		"cache/a.yaml": cacheDoc(cacheA, ""),
	})}
	var log out
	require.NoError(t, pushed(t.Context(), builder(t, co, r, deploy.WithRegions(schema.Preview("region-1", "region-2"))), work(), &log))
	require.Equal(t, []string{cacheA}, heldIn(t, r, "region-2"))

	log = out{}
	require.NoError(t, pushed(t.Context(), builder(t, co, r, deploy.WithRegions(schema.Preview("region-1"))), work(), &log))
	require.Contains(t, log.String(), "published as revision 2")
	require.Equal(t, []string{cacheA}, heldIn(t, r, "region-1"))
	_, err := r.ResolveView(t.Context(), shopID, "prod", "region-2")
	require.ErrorIs(t, err, manifests.ErrNoView)
	as, err := r.Assigned(t.Context(), "region-2")
	require.NoError(t, err)
	require.Empty(t, as)

	// A cloud serving no regions replaces region-1 with its one default region.
	log = out{}
	require.NoError(t, pushed(t.Context(), builder(t, co, r, deploy.WithRegions(schema.WithNoRegions())), work(), &log))
	require.Contains(t, log.String(), "published as revision 3")
	m, _, err := r.Manifest(t.Context(), shopID, "prod")
	require.NoError(t, err)
	require.Len(t, m.Views, 1)
	require.Contains(t, m.Views, schema.DefaultRegion)
}

type manifestless struct{ *manifestsService.State }

func (manifestless) Manifest(context.Context, string, string) (manifests.Manifest, manifests.ObjectID, error) {
	return manifests.Manifest{}, "", errors.New("manifest unreadable")
}

func TestAnUnreadableManifestFailsTheDeploy(t *testing.T) {
	r := registry(t)
	co := &checkout{dir: configDir(t, map[string]string{
		"project.yaml": viewProject,
		"cache/a.yaml": cacheDoc(cacheA, ""),
	})}
	regions := deploy.WithRegions(schema.Preview("region-1"))
	require.NoError(t, pushed(t.Context(), builder(t, co, r, regions), work(), &out{}))
	require.ErrorContains(t, pushed(t.Context(), builder(t, co, manifestless{r}, regions), work(), &out{}), "manifest unreadable")
}
