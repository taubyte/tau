package interp_test

import (
	"context"
	"testing"
	"time"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	"github.com/taubyte/tau/pkg/tcc/interp/decompile"
	"gotest.tools/v3/assert"
)

// rootScalarSchema is a project whose root declares its own scalars.
func rootScalarSchema(attrs ...*engine.Attribute) (engine.Schema, *engine.Node) {
	root := engine.Root(append([]*engine.Attribute{engine.String("id"), engine.String("name")}, attrs...)).
		With(engine.Leaf("project"), engine.Identity("id", "name"))
	return engine.SchemaDefinition(root), root
}

// A SCALAR THE ROOT DECLARES IS CONVERTED as one a resource declares is: a size in a
// block of the root compiles to bytes and a duration to nanoseconds, and both
// decompile back to what an author writes. A root that writes no block converts
// nothing.
func TestTheRootsScalarsAreConvertedBothWays(t *testing.T) {
	project, root := rootScalarSchema(engine.Bytes(engine.Key("keeps", "size")), engine.Duration(engine.Key("keeps", "for")))
	c, err := interp.New(project, root, interp.WithVirtual(memFs(t, map[string]string{
		"/project.yaml": "id: root\nname: shop\nkeeps:\n    size: 2KB\n    for: 1s\n",
	}), "/"))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)
	assert.DeepEqual(t, obj.Flat()["keeps"], map[string]any{"size": int64(2000), "for": int64(time.Second)})

	out := fsys.NewMem()
	d, err := decompile.New(project, root, decompile.WithVirtual(out, "/"))
	assert.NilError(t, err)
	assert.NilError(t, d.Decompile(obj))
	keeps := readDoc(t, out, "/project.yaml")["keeps"].(map[string]any)
	assert.Equal(t, keeps["size"], "2KB")
	back, err := time.ParseDuration(keeps["for"].(string))
	assert.NilError(t, err)
	assert.Equal(t, back, time.Second)

	c, err = interp.New(project, root, interp.WithVirtual(memFs(t, map[string]string{"/project.yaml": "id: root\nname: shop\n"}), "/"))
	assert.NilError(t, err)
	obj, _, err = c.Compile(context.Background())
	assert.NilError(t, err)
	_, written := obj.Flat()["keeps"]
	assert.Assert(t, !written)
}

// A SCALAR ON THE ROOT ITSELF has nothing to convert it in, and is refused rather
// than carried as the string an author wrote.
func TestAScalarOnTheRootItselfIsRefused(t *testing.T) {
	project, root := rootScalarSchema(engine.Bytes("size"))
	c, err := interp.New(project, root, interp.WithVirtual(memFs(t, map[string]string{
		"/project.yaml": "id: root\nname: shop\nsize: 2KB\n",
	}), "/"))
	assert.NilError(t, err)
	_, _, err = c.Compile(context.Background())
	assert.ErrorContains(t, err, "size is a scalar at the top of the root")
}
