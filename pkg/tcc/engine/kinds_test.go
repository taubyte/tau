package engine

import (
	"testing"

	"gotest.tools/v3/assert"
)

func kindsRoot() *Node {
	return Root(Attributes(String("id")),
		DefineGroup("things", DefineIter([]*Attribute{
			String("id", InSet("a", "b")),
			String("other", Ref("things")),
			Duration("wait"),
		}).With(Resource("things", "Thing", "Thing", "things"), Answers())),
		DefineGroup("empty"),
		DefineScope("scope", []*Attribute{String("id")}, Singular("Scope")),
	)
}

func TestKindsYieldsEveryKeyedGroupWithItsIterator(t *testing.T) {
	root := kindsRoot().Children
	var keys []string
	for key, iter := range Kinds(root) {
		keys = append(keys, key)
		assert.Assert(t, iter != nil)
	}
	assert.DeepEqual(t, keys, []string{"things", "scope"})

	for range Kinds(root) {
		break
	}
}

func TestKindOfFindsAKindsIterator(t *testing.T) {
	root := kindsRoot().Children
	assert.Equal(t, KindOf(root, "things"), root[0].Children[0])
	assert.Assert(t, KindOf(root, "empty") == nil)
	assert.Assert(t, KindOf(root, "missing") == nil)
	assert.Assert(t, KindOf(nil, "things") == nil)

	document := &Node{Attributes: Attributes(String("title"))}
	assert.Equal(t, KindOf([]*Node{{Children: []*Node{document}}}, ""), document)
}

func TestTypedAnnotationsReadWhatTheDeclarationsSet(t *testing.T) {
	root := kindsRoot().Children
	things := KindOf(root, "things")

	r, ok := ResourceOf(things)
	assert.Assert(t, ok)
	assert.Equal(t, r[1], "Thing")
	assert.Assert(t, AnswersOf(things))
	assert.Equal(t, SingularOf(KindOf(root, "scope")), "Scope")
	assert.Equal(t, SingularOf(things), "")

	enum, ok := EnumOf(things.Attributes[0])
	assert.Assert(t, ok)
	assert.DeepEqual(t, enum, []string{"a", "b"})
	spec, ok := RefOf(things.Attributes[1])
	assert.Assert(t, ok)
	assert.Equal(t, spec.Group, "things")
	sc, ok := ScalarOf(things.Attributes[2])
	assert.Assert(t, ok)
	assert.Equal(t, sc.ID, "duration")

	_, ok = RefOf(things.Attributes[0])
	assert.Assert(t, !ok)
	_, ok = ResourceOf(KindOf(root, "scope"))
	assert.Assert(t, !ok)
}

func TestAnnotationsOfNothingAreAbsent(t *testing.T) {
	_, ok := ResourceOf(nil)
	assert.Assert(t, !ok)
	assert.Assert(t, !AnswersOf(nil))
	assert.Equal(t, SingularOf(nil), "")
	_, ok = RefOf(nil)
	assert.Assert(t, !ok)
	_, ok = EnumOf(nil)
	assert.Assert(t, !ok)
	_, ok = ScalarOf(nil)
	assert.Assert(t, !ok)

	_, ok = GroupAnnotation[int](&Node{Meta: map[string]any{"n": "not an int"}}, "n")
	assert.Assert(t, !ok)
}
