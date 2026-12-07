package schema_test

import (
	"context"
	"path"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"gotest.tools/v3/assert"
)

// A resource's own folder holds its content, never config: a project compiles the
// same with files there, at the root and in a scope, as without them.
func TestAResourcesContentFolderIsNotConfig(t *testing.T) {
	compiled := func(content ...string) map[string]any {
		t.Helper()
		fs := fsys.NewMem()
		assert.NilError(t, copyTree(fs, "../fixtures/basic", "/"))
		for _, p := range content {
			assert.NilError(t, fs.MkdirAll(path.Dir(p), 0o755))
			assert.NilError(t, fs.WriteFile(p, []byte("content"), 0o644))
		}
		s, err := schema.NewSession(fs, "/")
		assert.NilError(t, err)
		obj, _, err := s.Compile(context.Background(), schema.CompileOptions{Project: testProject, Branch: "main"})
		assert.NilError(t, err)
		for _, p := range content {
			_, ok := s.ResourceAt(p)
			assert.Assert(t, !ok, "%s read as a resource", p)
		}
		return obj.Flat()
	}
	assert.DeepEqual(t, compiled(
		"/package/paylib/main.go",
		"/package/paylib/lib/util.go",
		"/package/shop-site/index.html",
		"/package/shop-site/assets/app.yaml",
		"/namespace/shop/package/notify-code/main.go",
	), compiled())
}
