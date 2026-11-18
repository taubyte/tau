package result_test

import (
	"testing"

	"github.com/spf13/afero"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/wasm/result"
	"gotest.tools/v3/assert"
)

func compile(t *testing.T, cut result.Cut) map[string]any {
	out, err := result.Compile(memFs(t, files(t)), "main", schema.UnissuedProject, cut)
	assert.NilError(t, err)
	return out
}

func TestCompileAnswersEveryKey(t *testing.T) {
	out := compile(t, result.NoRegions{})
	for _, key := range []string{"object", "indexes", "projectLabel", "findings", "loweredFiles", "lowered",
		"names", "resources", "scopes", "relations", "views", "validations"} {
		_, ok := out[key]
		assert.Assert(t, ok, "no %s", key)
	}
	assert.Assert(t, len(out["resources"].([]map[string]any)) > 0)
	assert.Assert(t, len(out["relations"].([]map[string]any)) > 0)
	assert.Assert(t, len(out["loweredFiles"].(map[string]any)) > 0)
	lowered := out["lowered"].(map[string]any)
	assert.Assert(t, len(lowered["produced"].(map[string]any)) > 0)
	assert.Assert(t, len(lowered["resources"].([]map[string]any)) > 0)
}

func TestCompileCutsViews(t *testing.T) {
	// The fixture names two regions, so the build with none refuses to cut it.
	views := compile(t, result.NoRegions{})["views"].(map[string]any)
	assert.DeepEqual(t, views["destinations"], []string{schema.DefaultRegion})
	assert.DeepEqual(t, views["named"], []string{"region-1", "region-2"})
	_, refused := views["refused"]
	assert.Assert(t, refused)

	views = compile(t, result.Named{})["views"].(map[string]any)
	assert.DeepEqual(t, views["destinations"], []string{"region-1", "region-2"})
	byRegion := views["views"].(map[string]any)
	assert.Equal(t, len(byRegion), 2)
	one := byRegion["region-1"].(map[string]any)
	assert.Assert(t, len(one["roles"].(map[string]any)) > 0)

	views = compile(t, result.Listed{"region-2"})["views"].(map[string]any)
	assert.DeepEqual(t, views["destinations"], []string{"region-2"})
}

func TestViewsInAnEnvironment(t *testing.T) {
	out := compile(t, result.NoRegions{})
	flat := map[string]any{"object": out["object"], "indexes": out["indexes"]}
	views := result.Views(flat, "prod", schema.Preview("region-1"))
	assert.DeepEqual(t, views["destinations"], []string{"region-1"})
}

func TestCompileRefusesBrokenConfig(t *testing.T) {
	fs := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fs, "/project.yaml", []byte("name: [unclosed"), 0o644))
	_, err := result.Compile(fs, "main", schema.UnissuedProject, result.NoRegions{})
	assert.ErrorContains(t, err, "")
}
