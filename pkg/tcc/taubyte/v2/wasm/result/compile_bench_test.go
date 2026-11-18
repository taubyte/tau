package result_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/wasm/result"
	"gotest.tools/v3/assert"
)

// files is the fixture as the explorer hands it over: { path: contents }.
func files(tb testing.TB) map[string]string {
	root := "../../fixtures/basic"
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		out[filepath.ToSlash(rel)] = string(body)
		return err
	})
	assert.NilError(tb, err)
	return out
}

func memFs(tb testing.TB, files map[string]string) afero.Fs {
	fs := afero.NewMemMapFs()
	for path, body := range files {
		assert.NilError(tb, afero.WriteFile(fs, "/"+path, []byte(body), 0o644))
	}
	return fs
}

// BenchmarkCompile is the explorer's keystroke: compile(files, { branch: "main" }),
// down to the JSON the page parses.
func BenchmarkCompile(b *testing.B) {
	in := files(b)
	b.ReportAllocs()
	for b.Loop() {
		out, err := result.Compile(memFs(b, in), "main", schema.UnissuedProject, result.NoRegions{})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := json.Marshal(out); err != nil {
			b.Fatal(err)
		}
	}
}
