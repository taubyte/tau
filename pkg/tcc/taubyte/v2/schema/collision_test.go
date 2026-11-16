package schema_test

import (
	"context"
	"testing"

	"github.com/spf13/afero"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"gotest.tools/v3/assert"
)

func TestProducedTwiceNamesTheStep(t *testing.T) {
	fs := afero.NewMemMapFs()
	for path, body := range map[string]string{
		"/project.yaml":      "environments:\n    prod:\n        branches: [\"*\"]\nname: p\n",
		"/package/wasm.yaml": standingPackages["/package/wasm.yaml"],
		"/function/a.yaml":   "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage:\n    name: wasm\nexecution:\n    call: a\n    timeout: 10s\n    memory: 16MB\n",
		"/function/b.yaml":   "id: 7cb45ede-13c8-86c2-9ee6-b1f21bd3f584\npackage:\n    name: wasm\nexecution:\n    call: b\n    timeout: 10s\n    memory: 16MB\n",
		// two steps called the same thing, so both derive sync/w_s
		"/workflow/w.yaml": "id: bbe5f975-c1dd-86e1-bf62-5efb3a191c82\nstart: s\nsteps:\n    - name: s\n      call:\n          function: a\n    - name: s\n      call:\n          function: b\n",
	} {
		assert.NilError(t, afero.WriteFile(fs, path, []byte(body), 0644))
	}

	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	_, _, err = c.Compile(context.Background())
	assert.ErrorContains(t, err, "function/w_s is produced twice")
	assert.ErrorContains(t, err, "steps/0", "the error must say which step: %v", err)
	assert.ErrorContains(t, err, "steps/1", "the error must say which step: %v", err)
	assert.ErrorContains(t, err, "workflow/w", "and which resource to go and edit: %v", err)
}
