package engine

import (
	"slices"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

func fieldsKind() *Node {
	return DefineIter([]*Attribute{String("id"), String(Key("exec", "call")), nil},
		Nested(
			DefineBlock("build", []*Attribute{String(Key("dockerfile", "path"))},
				DefineList("steps", []*Attribute{String("name")}),
			),
			DefineGroup("variables", DefineIter([]*Attribute{String("value")},
				Nested(
					DefineBlock("from", []*Attribute{String("secret")}),
					DefineGroup("tags", DefineIter([]*Attribute{String("tag")})),
				),
			)),
			DefineGroup("held", DefineIter([]*Attribute{String("hidden")})),
			&Node{Attributes: []*Attribute{String("through")}},
		),
	)
}

// heldNamed holds the child groups by these names.
type heldNamed []string

func (h heldNamed) Holds(c *Node) bool {
	key, _ := c.Match.(string)
	for _, name := range h {
		if key == name {
			return true
		}
	}
	return false
}

// where is a field as a test reads it: the entries it is in, from the outermost,
// then its own path.
func where(f DocField) string {
	var in []string
	for e := f.In; e != nil; e = e.In {
		in = append([]string{e.Path()}, in...)
	}
	return strings.Join(append(in, f.Path()), " > ")
}

func TestFieldsOfWalksBlocksAndEntries(t *testing.T) {
	var got []string
	for f := range FieldsOf(fieldsKind(), heldNamed{"held"}) {
		got = append(got, where(f))
	}
	assert.DeepEqual(t, got, []string{
		"id",
		"exec/call",
		"build/dockerfile/path",
		"build/steps > name",
		"variables > value",
		"variables > from/secret",
		"variables > tags > tag",
		"through",
	})
}

func TestFieldsOfSaysWhereEachFieldIsDeclared(t *testing.T) {
	kind := fieldsKind()
	build := kind.Children[0]
	steps := build.Children[0]
	fields := map[string]DocField{}
	for f := range FieldsOf(kind, nil) {
		fields[where(f)] = f
	}

	assert.Equal(t, fields["id"].Holder, kind)
	assert.Assert(t, fields["id"].In == nil)
	assert.Equal(t, fields["build/dockerfile/path"].Holder, build)
	assert.DeepEqual(t, fields["build/dockerfile/path"].At, []string{"build"})

	step := fields["build/steps > name"]
	assert.Equal(t, step.In.Group, steps)
	assert.Equal(t, step.In.Holder, build)
	assert.Equal(t, step.In.Name(), "steps")
	assert.Assert(t, step.In.Group.Sequence)
	assert.Equal(t, step.Holder, steps.Children[0])

	_, held := fields["held > hidden"]
	assert.Assert(t, held, "nothing holds a child when holds is nil")
}

func TestFieldsOfStopsWhenAskedTo(t *testing.T) {
	for _, stop := range []string{"id", "build/dockerfile/path", "variables > from/secret", "variables > tags > tag"} {
		var got []string
		for f := range FieldsOf(fieldsKind(), nil) {
			got = append(got, where(f))
			if where(f) == stop {
				break
			}
		}
		assert.Equal(t, got[len(got)-1], stop)
	}
}

func TestFieldsOfWalksAScopeOnce(t *testing.T) {
	root := Root(Attributes(String("id")),
		DefineGroup("things", DefineIter([]*Attribute{String("name")}).With(Resource("things", "Thing", "Thing", "things"))),
		DefineScope("scope", []*Attribute{String("label")}),
	)
	var got []string
	for f := range FieldsOf(KindOf(root.Children, "scope"), nil) {
		got = append(got, where(f))
	}
	assert.DeepEqual(t, got, []string{"label", "things > name"})
	assert.Equal(t, len(slices.Collect(FieldsOf(nil, nil))), 0)
}
