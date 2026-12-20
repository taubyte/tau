package decompile

import (
	"context"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	"gopkg.in/yaml.v3"
	"gotest.tools/v3/assert"
)

// A reference whose kind a sibling names resolves in that kind, and is given back
// by name from that kind.
func pickRoot() *engine.Node {
	iter := func(kind string, attrs ...*engine.Attribute) *engine.Node {
		return engine.DefineGroup(kind, engine.DefineIter(append([]*engine.Attribute{
			engine.String("id", engine.Required()),
			engine.String("name"),
		}, attrs...), engine.Resource(kind, kind, kind, kind)))
	}
	return engine.Root(
		[]*engine.Attribute{engine.String("id")},
		iter("db"),
		iter("fn",
			engine.String(engine.Key("pick", "kind"), engine.Path("pick", "kind")),
			engine.String(engine.Key("pick", "name"), engine.Path("pick", "name"), engine.Ref("", engine.KindFrom(engine.Key("pick", "kind"))))),
	).With(engine.Leaf("project"), engine.Identity("id", "name"))
}

func TestAReferenceResolvesInTheKindItsSiblingNames(t *testing.T) {
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/project.yaml", []byte("id: root\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/db/orders.yaml", []byte("id: d1\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/fn/get.yaml", []byte("id: f1\npick:\n    kind: db\n    name: orders\n"), 0o644))
	root := pickRoot()
	layout := interp.WithLayout(interp.Layout{Resource: "{kind}/{name}.yaml"})
	c, err := interp.New(engine.SchemaDefinition(root), root, interp.WithVirtual(fs, "/"), layout)
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)
	pick, err := obj.Fetch("fn", "f1", "pick")
	assert.NilError(t, err)
	assert.Equal(t, pick.Get("name"), "d1")

	out := fsys.NewMem()
	assert.NilError(t, out.WriteFile("/project.yaml", nil, 0o644))
	d, err := New(engine.SchemaDefinition(root), root, WithVirtual(out, "/"))
	assert.NilError(t, err)
	assert.NilError(t, d.Decompile(obj))
	body, err := out.ReadFile("/fn/get.yaml")
	assert.NilError(t, err)
	var doc map[string]any
	assert.NilError(t, yaml.Unmarshal(body, &doc))
	assert.DeepEqual(t, doc["pick"], map[string]any{"kind": "db", "name": "orders"})
}
