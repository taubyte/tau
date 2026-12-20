package session

import (
	"testing"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"gotest.tools/v3/assert"
)

// A vocabulary tcc has never heard of, handed over as its root and nothing else.
func doorsRoot() *engine.Node {
	return engine.Root(
		[]*engine.Attribute{
			engine.String("key", engine.Generated(engine.GenUUID)),
			engine.String("title", engine.InSet("north", "south")),
		},
		engine.DefineGroup("room", engine.DefineIter([]*engine.Attribute{
			engine.String("key", engine.Required(), engine.Generated(engine.GenUUID)),
			engine.String("title"),
		}, engine.Resource("room", "Room", "Room", "room"))),
		engine.DefineGroup("door", engine.DefineIter([]*engine.Attribute{
			engine.String("key", engine.Required()),
			engine.String("swing", engine.InSet("in", "out")),
			engine.String("lock"),
			engine.String("code", engine.RequiredWhen("lock", "keypad")),
			engine.StringSlice("rooms", engine.Ref("room")),
			engine.String("to", engine.Path("to", engine.Either("room", "hall")), engine.Captures()),
			engine.String("to-name", engine.Path("to", engine.Either("room", "hall"), "name"),
				engine.Ref("", engine.KindFrom("to"))),
			engine.String("frame", engine.Path("frame", "wood")),
			engine.String("leaf", engine.Path(engine.Either("single", "double")), engine.Captures()),
			engine.String("hinges", engine.RequiredWhen("leaf")),
		}, engine.Resource("door", "Door", "Door", "door"))),
		engine.DefineGroup("wing", engine.DefineIterGroup([]*engine.Attribute{engine.String("key")}).
			With(engine.Leaf("plan"), engine.Singular("Wing"))),
		engine.DefineGroup("notes", engine.DefineIter([]*engine.Attribute{engine.String("text")})),
	).With(engine.Leaf("house"), engine.Identity("key", "title"))
}

func TestFromSchemaChecksFieldsWithNoCompile(t *testing.T) {
	b := FromSchema(doorsRoot())
	v := b.FieldValidator

	assert.NilError(t, v.ValidateField("door", []string{"swing"}, "in"))
	assert.ErrorContains(t, v.ValidateField("door", []string{"swing"}, "sideways"), "valid values here: in, out")
	assert.NilError(t, v.ValidateField("door", []string{"frame"}, map[string]any{"wood": "oak"}),
		"a mapping at a block is the block")
	assert.ErrorContains(t, v.ValidateField("door", []string{"nope"}, "x"), "unknown field")

	for _, group := range []string{"", "house"} {
		assert.NilError(t, v.ValidateField(group, []string{"title"}, "north"))
		assert.ErrorContains(t, v.ValidateField(group, []string{"title"}, "east"), "valid values here")
		assert.DeepEqual(t, v.Fields(group), [][]string{{"key"}, {"title"}})
	}
	assert.ErrorContains(t, v.ValidateField("", []string{"swing"}, "in"), "unknown field",
		"a group's field is not the root document's")

	required := v.RequiredFields("door")
	assert.Equal(t, len(required), 4, "%v", required)
	assert.DeepEqual(t, required[0].Path, []string{"key"})
	assert.Assert(t, required[0].When == nil)
	assert.DeepEqual(t, required[1].Path, []string{"code"})
	assert.DeepEqual(t, required[1].When, &FieldRef{Path: []string{"lock"}})
	assert.DeepEqual(t, required[1].WhenIn, []string{"keypad"})
	assert.DeepEqual(t, required[2].Opened, []string{"to"})
	assert.Equal(t, required[2].Switch, "to")
	assert.Assert(t, required[3].WhenBranch)
	assert.DeepEqual(t, required[3].WhenIn, []string{"single", "double"})
	assert.Equal(t, len(v.RequiredFields("")), 0)
}

func TestFromSchemaCompletesWhatTheSchemaDeclares(t *testing.T) {
	c := FromSchema(doorsRoot()).Completer

	fv, found := c.Field("door", []string{"swing"})
	assert.Assert(t, found)
	assert.DeepEqual(t, fv, FieldValues{Values: []string{"in", "out"}})

	fv, found = c.Field("door", []string{"rooms", "1"})
	assert.Assert(t, found)
	assert.DeepEqual(t, fv.Ref, &Reference{Group: "room"})

	fv, found = c.Field("door", []string{"to", "hall", "name"})
	assert.Assert(t, found)
	assert.DeepEqual(t, fv.Ref, &Reference{Group: "hall"}) // the key the document wrote

	fv, found = c.Field("house", []string{"title"})
	assert.Assert(t, found)
	assert.DeepEqual(t, fv.Values, []string{"north", "south"})

	_, found = c.Field("door", []string{"nope"})
	assert.Assert(t, !found)
}

func TestFromSchemaMintsTheGeneratedFields(t *testing.T) {
	g := FromSchema(doorsRoot()).Generator

	assert.Equal(t, g.GeneratedBy("room", []string{"key"}), engine.GenUUID)
	assert.Equal(t, g.GeneratedBy("", []string{"key"}), engine.GenUUID, "the root's own field")
	assert.Equal(t, g.GeneratedBy("room", []string{"title"}), "")
	assert.Equal(t, g.GeneratedBy("door", []string{"key"}), "")

	id, err := g.Generate(engine.GenUUID, "room/hall")
	assert.NilError(t, err)
	assert.Assert(t, id != "")
}

func TestFromSchemaLaysDocumentsOutAsTheSchemaDoes(t *testing.T) {
	l := FromSchema(doorsRoot()).Layout

	assert.Equal(t, l.RootDoc(), "house")
	assert.Equal(t, l.ContainerDoc("wing"), "plan")
	assert.Equal(t, l.ContainerDoc("door"), "")
	assert.DeepEqual(t, l.Kinds(), []Kind{
		{Name: "room", Group: "room"},
		{Name: "door", Group: "door"},
		{Name: "wing", Group: "wing", Container: true},
	})

	id, name := l.(IdentifiedLayout).Identity()
	assert.Equal(t, id, "key")
	assert.Equal(t, name, "title")
}

func TestASessionOverFromSchemaEditsTheVocabulary(t *testing.T) {
	b := FromSchema(doorsRoot())
	b.CompilerFor = pipelineCompiler
	s := newSession(t, b, map[string]string{
		"/house.yaml":          "key: x\ntitle: north\n",
		"/door/front.yaml":     "key: d1\nswing: sideways\n",
		"/door/back.yaml":      "key: d2\nto: {}\n",
		"/door/side.yaml":      "key: d3\nto:\n    hall: {}\n",
		"/door/garden.yaml":    "key: d4\ndouble: {}\n",
		"/room/hall.yaml":      "key: r1\ntitle: hall\n",
		"/wing/east/plan.yaml": "key: w1\n",
	})

	assert.Equal(t, len(s.Kinds()), 3)

	issues := s.ValidateResource([]string{"door", "front"})
	assert.Equal(t, len(issues), 1, "%v", issues)
	assert.DeepEqual(t, issues[0].Field, []string{"swing"})
	assert.DeepEqual(t, s.ValidateResource([]string{"door", "back"}), []FieldIssue{{
		Field: []string{"to"}, Message: "attribute to has an empty key: write one of to/room or to/hall",
		File: "/door/back.yaml", Line: 2, Column: 5,
	}})
	// a door with no leaf written has chosen none, so needs no hinges
	assert.Equal(t, len(s.ValidateResource([]string{"door", "side"})), 0)
	garden := s.ValidateResource([]string{"door", "garden"})
	assert.Equal(t, len(garden), 1, "%v", garden)
	assert.DeepEqual(t, garden[0].Field, []string{"hinges"})

	id, err := s.Generate([]string{"room", "hall"}, []string{"key"})
	assert.NilError(t, err)
	assert.Assert(t, id != "")

	got, err := s.Complete([]string{"door", "front"}, []string{"swing"}, "o")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"out"})
}
