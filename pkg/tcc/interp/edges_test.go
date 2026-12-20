package interp

import (
	"testing"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"gotest.tools/v3/assert"
)

// edgeVocab references db every way the engine can say it: by id, kept as written,
// with the kind picked by a sibling, toward the declarer, from a keyed entry, from a
// list element and from a group inside a block.
func edgeVocab() covVocab {
	return covVocab{
		fnIndex: noIndex{},
		fnAttrs: []*engine.Attribute{
			engine.String("named", engine.Ref("db", engine.ByName(), engine.Serves())),
			engine.String(engine.Key("pick", "kind"), engine.Path("pick", "kind")),
			engine.String(engine.Key("pick", "name"), engine.Path("pick", "name"), engine.Ref("", engine.KindFrom(engine.Key("pick", "kind")), engine.ByName())),
			engine.String("back", engine.Ref("db", engine.Inbound())),
		},
		fnExtra: []any{engine.Nested(
			engine.DefineGroup("reach", engine.DefineIter([]*engine.Attribute{engine.String("name"), engine.StringSlice("ops")},
				engine.NamedBy(engine.Ref("db", engine.NameFrom("name"))))),
			engine.DefineList("steps", []*engine.Attribute{engine.String("call", engine.Ref("db", engine.ByName()))},
				engine.Nested(engine.DefineBlock("via", []*engine.Attribute{engine.String("db", engine.Ref("db", engine.ByName()))}))),
			engine.DefineBlock("build", nil, engine.DefineGroup("inputs", engine.DefineIter([]*engine.Attribute{engine.String("name", engine.Ref("db"))}))),
		)},
	}
}

var edgeProject = covWith(covProject, map[string]string{
	"/fn/a.yaml": "id: f1\nstore: orders\nreads: [orders]\nnamed: orders\nback: orders\n" +
		"pick:\n    kind: db\n    name: orders\n" +
		"reach:\n    main:\n        ops: [x]\n    orders:\n        ops: [x]\n    other:\n        name: /shop/local\n        ops: [x]\n" +
		"steps:\n    - call: orders\n    - call: ghost\n      via:\n          db: /shop/local\n" +
		"build:\n    inputs:\n        lib:\n            name: orders\n",
	"/space/shop/space/eu/fn/c.yaml": "id: f3\nreads: [/shop/local]\nnamed: ghost\n",
})

func TestTheCompileRecordsTheEdgesItResolved(t *testing.T) {
	flat, _, err := covCompile(t, edgeVocab(), edgeProject)
	assert.NilError(t, err)

	assert.DeepEqual(t, ResolvedOf(flat).Edges, []Edge{
		{From: "f1", To: "d1", Kind: "db", Field: "back", Inbound: true},
		{From: "f1", To: "d1", Kind: "db", Field: "named", Serves: true, ByName: true},
		{From: "f1", To: "d1", Kind: "db", Field: "pick/name", ByName: true},
		{From: "f1", To: "d1", Kind: "db", Field: "reads"},
		{From: "f1", To: "d1", Kind: "db", Field: "store"},
		{From: "f1", To: "d1", Kind: "db", In: "build/inputs", Entry: "lib", Field: "name"},
		{From: "f1", To: "d1", Kind: "db", In: "reach", Entry: "orders"},
		{From: "f1", To: "d2", Kind: "db", In: "reach", Entry: "other"},
		{From: "f1", To: "d1", Kind: "db", In: "steps", Entry: "0", Ordered: true, Field: "call", ByName: true},
		{From: "f1", To: "d2", Kind: "db", In: "steps", Entry: "1", Ordered: true, Field: "via/db", ByName: true},
		{From: "f2", To: "d2", Kind: "db", Field: "reads"},
		{From: "f2", To: "d2", Kind: "db", Field: "store"},
		{From: "f3", To: "d2", Kind: "db", Field: "reads"},
	})

	a := covFn(t, flat, "fn", "f1")
	assert.Equal(t, a["named"], "orders", "a ByName reference keeps what was written")
	assert.Equal(t, covFn(t, flat, "fn", "f1", "build", "inputs", "lib")["name"], "d1")
}

func TestACompileWithNothingToRecordWritesNoRecord(t *testing.T) {
	v := covVocab{fnIndex: noIndex{}}
	flat, _, err := covCompile(t, v, map[string]string{"/project.yaml": "id: root\n", "/db/orders.yaml": "id: d1\n"})
	assert.NilError(t, err)
	_, has := flat[ResolvedKey]
	assert.Assert(t, !has)
	assert.Equal(t, len(ResolvedOf(flat).Edges), 0)

	flat, _, err = covCompile(t, covVocab{}, covProject)
	assert.NilError(t, err)
	_, has = flat[ResolvedKey]
	assert.Assert(t, !has, "nowhere beside the project to put it")
}

func TestARestrictionKeepsTheEdgesBothEndsOfWhichItKeeps(t *testing.T) {
	v := edgeVocab()
	flat, _, err := covCompile(t, v, edgeProject)
	assert.NilError(t, err)

	// d2 and everything referencing it by id go together, or the cut is not closed
	referencing := map[string]bool{"d2": true, "f2": true, "f3": true}
	cut, err := Restrict(v.root(), flat, func(id string) bool { return !referencing[id] })
	assert.NilError(t, err)
	for _, e := range ResolvedOf(cut).Edges {
		assert.Assert(t, e.To != "d2", "%+v", e)
	}
	assert.Equal(t, len(ResolvedOf(cut).Edges), 8, "the five edges to d2 are gone")

	empty, err := Restrict(v.root(), map[string]any{ResolvedKey: map[string]any{}}, func(string) bool { return true })
	assert.NilError(t, err)
	assert.DeepEqual(t, empty[ResolvedKey], map[string]any{})
}

func TestAGroupInsideAnEntryIsAddressedThroughIt(t *testing.T) {
	h := holder{from: "f1"}.entryOf("uses", "main", false).block("conn")
	assert.Equal(t, h.group("pins"), "uses/main/conn/pins")
	assert.Equal(t, h.field([]string{"db"}), "conn/db")
}

func TestAKeyedReferenceAloneUsesTheReferencePass(t *testing.T) {
	g := mkResGroup("widgets", []*engine.Attribute{{Name: "id"}}, nil)
	engine.NamedBy(engine.Ref("widgets"))(g.Children[0])
	assert.Assert(t, usesRefs(mkRoot(g)))
}

func TestTheRecordReadsBackAfterAWireFormat(t *testing.T) {
	flat := map[string]any{ResolvedKey: map[string]any{"edges": []map[string]any{
		{"from": "a", "to": "b", "kind": "db", "in": "steps", "entry": "1", "ordered": true, "field": "call", "inbound": true, "serves": true, "by_name": true},
	}}}
	assert.DeepEqual(t, ResolvedOf(flat).Edges, []Edge{
		{From: "a", To: "b", Kind: "db", In: "steps", Entry: "1", Ordered: true, Field: "call", Inbound: true, Serves: true, ByName: true},
	})
	assert.Equal(t, len(entriesOf("not a list")), 0)
}
