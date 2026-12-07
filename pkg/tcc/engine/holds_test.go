package engine

import (
	"testing"

	"gotest.tools/v3/assert"
)

// Every resource holds the root's groups after its own, but those it Omits; a scope and a
// plain document hold none of them.
func TestEveryResourceHoldsTheRootsGroups(t *testing.T) {
	own := DefineGroup("own", DefineIter(nil))
	reaches := DefineGroup("reaches", DefineIter(nil))
	calls := DefineGroup("calls", DefineIter(nil))
	root := Root(Attributes(String("id")),
		DefineGroup("fn", DefineIter(nil, Nested(own), Resource("fn", "Fn", "Fn", "fn"))),
		DefineGroup("db", DefineIter(nil, Resource("db", "Db", "Db", "db"), Omits("calls"))),
		DefineGroup("settings", DefineIter(nil)),
		DefineScope("space", nil),
	).With(EveryResourceHolds(reaches, calls))

	fn, db := KindOf(root.Children, "fn"), KindOf(root.Children, "db")
	assert.DeepEqual(t, fn.Children, []*Node{own, reaches, calls})
	assert.DeepEqual(t, db.Children, []*Node{reaches})
	assert.Assert(t, fn.Nested && db.Nested && reaches.Nested && calls.Nested)

	assert.Equal(t, len(KindOf(root.Children, "settings").Children), 0)
	assert.Assert(t, !KindOf(root.Children, "settings").Nested)
	space := KindOf(root.Children, "space")
	for _, held := range space.Children {
		assert.Assert(t, held != reaches && held != calls)
	}
}
