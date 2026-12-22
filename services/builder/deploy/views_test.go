package deploy_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/builder/deploy"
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

// viewFor is the view a run cut for a region, if it cut one.
func viewFor(o *out, region string) (manifests.View, bool) {
	for _, v := range o.deployed["prod"].Views {
		if v.Destination == region {
			return v, true
		}
	}
	return manifests.View{}, false
}

// heldIn is the ids of every cache the view a run cut for a region holds.
func heldIn(t *testing.T, o *out, region string) []string {
	t.Helper()
	v, ok := viewFor(o, region)
	require.True(t, ok, "no view for %s: %s", region, o.String())
	c := new(pb.Compiled)
	require.NoError(t, c.UnmarshalVT(v.Compiled))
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

func TestADeployCutsOneViewPerRegion(t *testing.T) {
	co := &checkout{dir: configDir(t, map[string]string{
		"project.yaml":              viewProject,
		"namespace/eu/meta.yaml":    "id: f9613ba3-c19c-856b-adf6-74f5a8f900d1\nregions:\n    in: [region-1]\n",
		"namespace/us/meta.yaml":    "id: e9c478a4-b594-8271-aab8-62fb8a057379\nregions:\n    in: [region-2]\n",
		"namespace/eu/cache/a.yaml": cacheDoc(cacheA, ""),
		"namespace/us/cache/b.yaml": cacheDoc(cacheB, ""),
	})}
	var log out
	require.NoError(t, pushed(t.Context(), builder(t, co, deploy.WithRegions(schema.Preview("region-1", "region-2"))), work(), &log))
	require.Contains(t, log.String(), "prod in region-1: 1 resources")
	require.Equal(t, []string{cacheA}, heldIn(t, &log, "region-1"))
	require.Equal(t, []string{cacheB}, heldIn(t, &log, "region-2"))
	_, cut := viewFor(&log, "region-3")
	require.False(t, cut, "a region the cloud does not serve gets no view")

	// A cloud that serves one more region cuts an empty view for it.
	log = out{}
	require.NoError(t, pushed(t.Context(), builder(t, co, deploy.WithRegions(schema.Preview("region-1", "region-2", "region-3"))), work(), &log))
	require.Contains(t, log.String(), "prod in region-3: nothing placed")
	require.Empty(t, heldIn(t, &log, "region-3"))

	// A RESOURCE REMOVED IS GONE FROM ITS REGION'S VIEW, which is told so by an empty one.
	require.NoError(t, os.Remove(filepath.Join(co.dir, "namespace/us/cache/b.yaml")))
	log = out{}
	require.NoError(t, pushed(t.Context(), builder(t, co, deploy.WithRegions(schema.Preview("region-1", "region-2", "region-3"))), work(), &log))
	require.Contains(t, log.String(), "prod in region-2: nothing placed")
	require.Empty(t, heldIn(t, &log, "region-2"))
}

func TestADeployReachingAcrossRegionsIsRefused(t *testing.T) {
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
	err := pushed(t.Context(), builder(t, co, deploy.WithRegions(schema.Preview("region-1", "region-2"))), work(), &log)
	require.ErrorIs(t, err, deploy.ErrBroken)
	require.ErrorContains(t, err, `function/f in us: reaches cache/a, which does not run in "region-2" where this does`)
	require.Empty(t, log.deployed)
}

func TestADroppedRegionIsCutNoView(t *testing.T) {
	co := &checkout{dir: configDir(t, map[string]string{
		"project.yaml": viewProject,
		"cache/a.yaml": cacheDoc(cacheA, ""),
	})}
	var log out
	require.NoError(t, pushed(t.Context(), builder(t, co, deploy.WithRegions(schema.Preview("region-1", "region-2"))), work(), &log))
	require.Equal(t, []string{cacheA}, heldIn(t, &log, "region-2"))

	log = out{}
	require.NoError(t, pushed(t.Context(), builder(t, co, deploy.WithRegions(schema.Preview("region-1"))), work(), &log))
	require.Equal(t, []string{cacheA}, heldIn(t, &log, "region-1"))
	_, cut := viewFor(&log, "region-2")
	require.False(t, cut)

	// A cloud serving no regions cuts one view, for its one default region.
	log = out{}
	require.NoError(t, pushed(t.Context(), builder(t, co, deploy.WithRegions(schema.WithNoRegions())), work(), &log))
	require.Len(t, log.deployed["prod"].Views, 1)
	require.Equal(t, []string{cacheA}, heldIn(t, &log, schema.DefaultRegion))
}
