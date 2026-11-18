package engine

import (
	"testing"

	"github.com/spf13/afero"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
	"gotest.tools/v3/assert"
)

func loadsSchema() Schema {
	return SchemaDefinition(Root(
		Attributes(String("id")),
		DefineGroup("things", DefineIter([]*Attribute{
			String("id", Required()),
			String("note"),
			String("label", Path("parts", "label")),
		}, Nested(DefineGroup("parts", DefineIter([]*Attribute{String("size")}))))),
	))
}

func readThings(t *testing.T, schema Schema, files map[string]string, parsed *yaseer.Parsed, loads *Loads) map[string]any {
	t.Helper()
	fs := afero.NewMemMapFs()
	for path, body := range files {
		assert.NilError(t, afero.WriteFile(fs, path, []byte(body), 0o644))
	}
	e, err := NewSharing(schema, nil, loads, yaseer.VirtualFS(fs, "/"), yaseer.ReadOnly(parsed))
	assert.NilError(t, err)
	obj, err := e.ProcessFor(nil)
	assert.NilError(t, err)
	return obj.Flat()["things"].(map[string]any)
}

func TestEnginesSharingLoadsReadAnUnchangedDocumentOnce(t *testing.T) {
	same := "id: one\nnote: kept\nparts:\n    label: x\n    a: {size: s}\n"
	first := map[string]string{"/things/one.yaml": same, "/things/two.yaml": "id: two\n"}
	second := map[string]string{"/things/one.yaml": same, "/things/two.yaml": "id: two\nnote: changed\n"}

	schema, parsed, loads := loadsSchema(), yaseer.NewParsed(), NewLoads()
	readThings(t, schema, first, parsed, loads)
	assert.Assert(t, len(loads.kept) > 0)
	// What the first engine kept is marked, so a load that took it shows it.
	for _, obj := range loads.kept {
		obj.Set("taken", true)
	}
	got := readThings(t, schema, second, parsed, loads)

	one, two := got["one"].(map[string]any), got["two"].(map[string]any)
	assert.Equal(t, one["taken"], true)
	_, retaken := two["taken"]
	assert.Assert(t, !retaken, "a document that changed was not read again")

	delete(one, "taken")
	fresh := readThings(t, schema, second, yaseer.NewParsed(), nil)
	assert.DeepEqual(t, got, fresh)
}

func TestAReadingIsSpelledWhole(t *testing.T) {
	vars := Vars{{Name: "env", Values: []string{"a", "b"}}}
	assert.Assert(t, spellReading(Bound{"env": "a"}, vars) != spellReading(Bound{"env": "b"}, vars))
	assert.Assert(t, spellReading(nil, vars) != spellReading(nil, Vars{{Name: "env", Values: []string{"a"}}}))
	assert.Equal(t, spellClaimed(nil), "")
	assert.Equal(t, spellClaimed([]map[string]bool{{"b": true, "a": true}}), "\x02a\x02b")
}
