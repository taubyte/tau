package engine

import (
	"testing"

	"github.com/spf13/afero"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
	"gotest.tools/v3/assert"
)

// A list element holding one-of choices: which block is written is the choice, at
// two levels, the way a gateway's route ends in a handler or a router.
func choiceListSchema() Schema {
	return SchemaDefinition(Root(
		Attributes(String("id")),
		DefineGroup("things",
			DefineIter([]*Attribute{String("id", Required())},
				Nested(DefineList("routes", []*Attribute{
					String("path", Required()),
					String(Key("target"), Path(Either("handler", "router")), Captures(), Required()),
					String(Key("handler", "kind"), Path("handler", Either("function", "service")), Captures()),
					String(Key("handler", "name"), Path("handler", Either("function", "service"), "name"), RequiredWhen(Key("target"), "handler")),
					String(Key("router", "name"), Path("router", "name"), RequiredWhen(Key("target"), "router")),
				})),
			),
		),
	))
}

const choiceDoc = "id: one\nroutes:\n    - path: /a\n      handler:\n        function:\n          name: f\n    - path: /\n      router:\n        name: r\n"

func compileChoices(t *testing.T, doc string) (map[string]any, error) {
	t.Helper()
	fs := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fs, "/config.yaml", []byte("id: root\n"), 0o644))
	assert.NilError(t, afero.WriteFile(fs, "/things/one.yaml", []byte(doc), 0o644))
	e, err := New(choiceListSchema(), yaseer.VirtualFS(fs, "/"))
	assert.NilError(t, err)
	obj, err := e.Process()
	if err != nil {
		return nil, err
	}
	return obj.Flat(), nil
}

func TestListElementTakesAChoice(t *testing.T) {
	flat, err := compileChoices(t, choiceDoc)
	assert.NilError(t, err)
	routes := flat["things"].(map[string]any)["one"].(map[string]any)["routes"].([]any)
	assert.DeepEqual(t, routes, []any{
		map[string]any{"path": "/a", "target": "handler", "handler": map[string]any{"kind": "function", "name": "f"}},
		map[string]any{"path": "/", "target": "router", "router": map[string]any{"name": "r"}},
	})

	_, err = compileChoices(t, "id: one\nroutes:\n    - path: /a\n")
	assert.ErrorContains(t, err, "target", "an entry must take one of the choices")

	_, err = compileChoices(t, "id: one\nroutes:\n    - path: /a\n      handler:\n        function: {name: f}\n      router:\n        name: r\n")
	assert.ErrorContains(t, err, "router", "an entry takes one choice, never two")
}

// Written back, an element is the blocks its author chose, so it compiles again to
// the same thing.
func TestListElementChoiceRoundTrips(t *testing.T) {
	src := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(src, "/config.yaml", []byte("id: root\n"), 0o644))
	assert.NilError(t, afero.WriteFile(src, "/things/one.yaml", []byte(choiceDoc), 0o644))
	in, err := New(choiceListSchema(), yaseer.VirtualFS(src, "/"))
	assert.NilError(t, err)
	obj, err := in.Process()
	assert.NilError(t, err)

	dst := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(dst, "/config.yaml", []byte(""), 0o644))
	out, err := New(choiceListSchema(), yaseer.VirtualFS(dst, "/"))
	assert.NilError(t, err)
	assert.NilError(t, out.Dump(obj))

	back, err := afero.ReadFile(dst, "/things/one.yaml")
	assert.NilError(t, err)
	assert.Equal(t, string(back), "id: one\nroutes:\n    - handler:\n        function:\n            name: f\n      path: /a\n    - path: /\n      router:\n        name: r\n")

	again, err := compileChoices(t, string(back))
	assert.NilError(t, err)
	assert.DeepEqual(t, again, obj.Flat())
}
