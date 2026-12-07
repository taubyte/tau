package engine

import (
	"errors"
	"slices"
	"testing"

	"gotest.tools/v3/assert"
)

func TestRootDocumentAddressesTheRootsOwnFields(t *testing.T) {
	root := Root([]*Attribute{
		String("id", Generated(GenUUID)),
		String("name", InSet("a", "b")),
	}, DefineGroup("g", DefineIter([]*Attribute{String("x")})))
	doc := RootDocument(root)

	assert.Equal(t, GeneratedBy(doc, "", []string{"id"}), GenUUID)
	assert.Equal(t, GeneratedBy(doc, "", []string{"name"}), "")
	assert.DeepEqual(t, CheckFields(doc, ""), [][]string{{"id"}, {"name"}})
	assert.NilError(t, ValidateField(doc, "", []string{"name"}, "a"))
	assert.ErrorContains(t, ValidateField(doc, "", []string{"name"}, "z"), "valid values here: a, b")
	assert.ErrorContains(t, ValidateField(doc, "", []string{"x"}, "v"), "unknown field",
		"a group's field is not the root's")
}

func TestValidateFieldHandsTheValidatorWhatTheCompileReads(t *testing.T) {
	noBad := Validator(func(v []string) error {
		if slices.Contains(v, "bad") {
			return errors.New("bad tag")
		}
		return nil
	})
	root := []*Node{DefineGroup("g", DefineIter([]*Attribute{
		StringSlice("tags", noBad),
		String("label", Validator(func(s string) error {
			if s != "42" {
				return errors.New("not 42")
			}
			return nil
		})),
		Int("port", Validator(func(n int) error {
			if n > 100 {
				return errors.New("too big")
			}
			return nil
		})),
	}))}

	assert.NilError(t, ValidateField(root, "g", []string{"tags"}, []any{"ok"}))
	assert.ErrorContains(t, ValidateField(root, "g", []string{"tags"}, []any{"ok", "bad"}), "bad tag")
	assert.NilError(t, ValidateField(root, "g", []string{"tags"}, []string{"ok"}))
	assert.ErrorContains(t, ValidateField(root, "g", []string{"tags"}, []any{1}), "expects array of strings")

	assert.NilError(t, ValidateField(root, "g", []string{"tags", "0"}, "ok"))
	assert.ErrorContains(t, ValidateField(root, "g", []string{"tags", "3"}, "bad"), "bad tag")

	assert.NilError(t, ValidateField(root, "g", []string{"label"}, 42), "an unquoted number is the string it spells")
	assert.ErrorContains(t, ValidateField(root, "g", []string{"label"}, 7), "not 42")
	assert.NilError(t, ValidateField(root, "g", []string{"port"}, "80"))
	assert.ErrorContains(t, ValidateField(root, "g", []string{"port"}, "8080"), "too big")
	assert.ErrorContains(t, ValidateField(root, "g", []string{"port"}, nil), "invalid type passed to validator",
		"a cleared field reaches the validator as it is")
}

func TestValidateFieldReadsAMappingAtABlockAsTheBlock(t *testing.T) {
	root := []*Node{DefineGroup("g", DefineIter([]*Attribute{
		String("source"),
		String("git", Path("source", "git")),
		String("name"),
	}))}
	assert.NilError(t, ValidateField(root, "g", []string{"source"}, map[string]any{"git": "x"}))
	assert.NilError(t, ValidateField(root, "g", []string{"source"}, "a/b"))
	assert.ErrorContains(t, ValidateField(root, "g", []string{"name"}, map[string]any{"x": "y"}), "expects string")
	assert.ErrorContains(t, ValidateField(root, "g", []string{"nope"}, map[string]any{}), "unknown field")
}

func TestReferredKindReadsTheSwitchOrThePath(t *testing.T) {
	root := []*Node{
		DefineGroup("doors", DefineIter([]*Attribute{
			String("kind", Path("to", Either("room", "hall")), Captures()),
			String("plain", Path("about", "kind")),
		})),
	}

	kind, at := ReferredKind(root, "doors", RefSpec{KindFrom: "kind"}, []string{"to", "hall", "name"})
	assert.Equal(t, kind, "hall")
	assert.Assert(t, at == nil)

	kind, at = ReferredKind(root, "doors", RefSpec{KindFrom: "plain"}, []string{"to", "name"})
	assert.Equal(t, kind, "")
	assert.DeepEqual(t, at, []string{"about", "kind"})

	kind, at = ReferredKind(root, "doors", RefSpec{KindFrom: "ghost"}, []string{"x"})
	assert.Equal(t, kind, "")
	assert.Assert(t, at == nil)
}

func TestAttributeAccessorsReadWhatWasDeclared(t *testing.T) {
	plain := String("plain")
	enum, isEnum := EnumOf(plain)
	assert.Assert(t, !isEnum && enum == nil)
	_, isRef := RefOf(plain)
	assert.Assert(t, !isRef)
	assert.Equal(t, GeneratorOf(plain), "")

	a := String("a", InSet("x", "y"), Ref("things", ByName()), Generated(GenUUID))
	enum, isEnum = EnumOf(a)
	assert.Assert(t, isEnum)
	assert.DeepEqual(t, enum, []string{"x", "y"})
	spec, isRef := RefOf(a)
	assert.Assert(t, isRef)
	assert.DeepEqual(t, spec, RefSpec{Group: "things", ByName: true})
	assert.Equal(t, GeneratorOf(a), GenUUID)
	assert.Equal(t, GeneratorOf(nil), "")
}

// A field of an entry is addressed through the entry: the group, a key or a position,
// then the field. What it names is read beside it in that entry.
func TestAnEntrysFieldsAreAddressedThroughTheEntry(t *testing.T) {
	root := []*Node{
		DefineGroup("doors", DefineIter([]*Attribute{String("plain")},
			Nested(
				DefineGroup("keys", DefineIter([]*Attribute{String("name"), StringSlice("tags"), String("note")},
					NamedBy(Ref("rooms", NameFrom("name"))))),
				DefineList("stops", []*Attribute{
					String("kind", Path("to", Either("room", "hall")), Captures()),
					String("target", Path("to", Either("room", "hall"), "name"), Ref("", KindFrom("kind"), ByName())),
					String("via", Path("about", "kind")),
					String("onward", Path("next", "name"), Ref("", KindFrom("via"), ByName())),
				}),
				DefineBlock("deep", nil, DefineGroup("inner", DefineIter([]*Attribute{String("x")}))),
			))),
	}

	a, element := FieldAt(root, "doors", []string{"keys", "front", "name"})
	assert.Equal(t, a.Name, "name")
	assert.Assert(t, !element)
	a, element = FieldAt(root, "doors", []string{"keys", "front", "tags", "2"})
	assert.Equal(t, a.Name, "tags")
	assert.Assert(t, element)
	a, _ = FieldAt(root, "doors", []string{"deep", "inner", "any", "x"})
	assert.Equal(t, a.Name, "x")
	a, _ = FieldAt(root, "doors", []string{"stops", "1", "to", "hall", "name"})
	assert.Equal(t, a.Name, "target")
	for _, unknown := range [][]string{
		{"stops", "first", "to", "hall", "name"}, {"stops", "1", "to", "attic", "name"},
		{"keys", "front"}, {"keys"}, {"keys", "front", "nope"}, {"deep", "inner"},
	} {
		a, _ := FieldAt(root, "doors", unknown)
		assert.Assert(t, a == nil, "%v", unknown)
	}

	key, ok := KeyAt(root, "doors", []string{"keys"})
	assert.Assert(t, ok)
	assert.Equal(t, key.Name, "key")
	key, ok = KeyAt(root, "doors", []string{"deep", "inner"})
	assert.Assert(t, ok && key == nil, "a group keyed by anything")
	for _, none := range [][]string{{"keys", "front"}, {"plain"}, {"deep"}} {
		_, ok = KeyAt(root, "doors", none)
		assert.Assert(t, !ok, "%v", none)
	}

	spec, ok := RefAt(root, "doors", []string{"keys", "front", "name"})
	assert.Assert(t, ok)
	assert.Equal(t, spec.Group, "rooms")
	for _, none := range [][]string{{"keys", "front", "note"}, {"plain"}, {"nope"}, {"deep", "inner", "a", "x"}} {
		_, ok = RefAt(root, "doors", none)
		assert.Assert(t, !ok, "%v", none)
	}
	spec, ok = RefAt(root, "doors", []string{"stops", "0", "to", "room", "name"})
	assert.Assert(t, ok)

	kind, at := ReferredKind(root, "doors", spec, []string{"stops", "0", "to", "room", "name"})
	assert.Equal(t, kind, "room")
	assert.Assert(t, at == nil)
	spec, _ = RefAt(root, "doors", []string{"stops", "4", "next", "name"})
	kind, at = ReferredKind(root, "doors", spec, []string{"stops", "4", "next", "name"})
	assert.Equal(t, kind, "")
	assert.DeepEqual(t, at, []string{"stops", "4", "about", "kind"})
}
