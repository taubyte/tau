package schema_test

import (
	"context"
	"testing"

	"github.com/spf13/afero"
	"gotest.tools/v3/assert"

	"github.com/taubyte/tau/pkg/tcc/interp"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// A RESOURCE'S ID IS A UUID AND ITS OWN WITHIN THE PROJECT: one another resource
// holds is refused, both named, and one that is not a UUID in its one spelling is
// refused where it was written.
func TestAResourceIdIsAUUIDOfItsOwn(t *testing.T) {
	compile := func(path, body string) error {
		fs := afero.NewMemMapFs()
		assert.NilError(t, copyTree(fs, "../fixtures/basic", "/"))
		assert.NilError(t, afero.WriteFile(fs, path, []byte(body), 0o644))
		c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
		assert.NilError(t, err)
		_, _, err = c.Compile(context.Background())
		return err
	}
	checkout, err := afero.ReadFile(afero.NewOsFs(), "../fixtures/basic/function/checkout.yaml")
	assert.NilError(t, err)
	id := string(checkout[len("id: "):len("id: 00000000-0000-0000-0000-000000000000")])

	err = compile("/package/again.yaml", "id: "+id+"\ntype: wasm\n")
	assert.ErrorIs(t, err, interp.ErrDuplicateID)
	assert.ErrorContains(t, err, id+" is the id of both")
	assert.ErrorContains(t, err, "function/checkout")
	assert.ErrorContains(t, err, "package/again")

	assert.ErrorContains(t, compile("/package/again.yaml", "id: QmYwAPJzv5CZsnA625s3Xf2nemtYgPpHdWEz79ojWnPbdG\ntype: wasm\n"),
		"is not a uuid")
	assert.ErrorContains(t, compile("/package/again.yaml", "id: 0190F3A4-7C1E-7D2A-9B3C-4D5E6F708192\ntype: wasm\n"),
		"write it 0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192")
	assert.NilError(t, compile("/package/again.yaml", "id: 0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192\ntype: wasm\n"))
}
