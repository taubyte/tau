package interp

import (
	"errors"
	"strings"
	"testing"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"gotest.tools/v3/assert"
)

// compiledEdges is edgeProject as the compile leaves it: every reference rewritten.
func compiledEdges(t *testing.T) (*engine.Node, map[string]any) {
	t.Helper()
	v := edgeVocab()
	flat, _, err := covCompile(t, v, edgeProject)
	assert.NilError(t, err)
	return v.root(), flat
}

// violated is the rule and place of each violation.
func violated(vs []Violation) []string {
	var out []string
	for _, v := range vs {
		out = append(out, string(v.Rule)+" "+v.At)
	}
	return out
}

func TestTheKernelAcceptsWhatTheCompileProduced(t *testing.T) {
	root, flat := compiledEdges(t)
	assert.DeepEqual(t, Recheck(root, flat), []Violation(nil))
	assert.DeepEqual(t, Recheck(restrictionRoot(), restrictionObject()), []Violation(nil))
}

func TestTheKernelRefusesADanglingReference(t *testing.T) {
	root, flat := compiledEdges(t)
	covFn(t, flat, "fn", "f1")["store"] = "ghost"
	got := Recheck(root, flat)
	assert.DeepEqual(t, violated(got), []string{"reference fn/f1/store"})
	assert.Assert(t, strings.Contains(got[0].Detail, "names nothing"), got[0].Detail)
}

func TestTheKernelRefusesAReferenceIntoTheWrongKind(t *testing.T) {
	root, flat := compiledEdges(t)
	covFn(t, flat, "fn", "f1")["reads"] = []any{"f1"}
	got := Recheck(root, flat)
	assert.DeepEqual(t, violated(got), []string{"reference fn/f1/reads"})
	assert.Assert(t, strings.Contains(got[0].Detail, "is a fn, not a db"), got[0].Detail)
}

func TestTheKernelRefusesAReferenceThatIsNotAnID(t *testing.T) {
	root, flat := compiledEdges(t)
	f1 := covFn(t, flat, "fn", "f1")
	f1["store"] = 42
	f1["reads"] = []any{"d1", 42}
	got := Recheck(root, flat)
	assert.DeepEqual(t, violated(got), []string{"reference fn/f1/reads", "reference fn/f1/store"})
	assert.Assert(t, strings.Contains(got[1].Detail, "holds 42, which is not an id"), got[1].Detail)
}

func TestTheKernelChecksAReferenceInAGroupInsideABlock(t *testing.T) {
	root, flat := compiledEdges(t)
	covFn(t, flat, "fn", "f1", "build", "inputs", "lib")["name"] = "ghost"
	assert.DeepEqual(t, violated(Recheck(root, flat)), []string{"reference fn/f1/build/inputs/lib/name"})
}

func TestTheKernelChecksAReferenceInAScope(t *testing.T) {
	root, flat := compiledEdges(t)
	covFn(t, flat, "space", "s1", "space", "s2", "fn", "f3")["reads"] = []string{"ghost"}
	assert.DeepEqual(t, violated(Recheck(root, flat)), []string{"reference space/s1/space/s2/fn/f3/reads"})
}

func TestTheKernelLeavesWhatIsKeptAsWrittenAlone(t *testing.T) {
	root, flat := compiledEdges(t)
	fn := covFn(t, flat, "fn", "f1")
	fn["named"] = "ghost"
	fn["store"] = ""
	delete(fn, "reads")
	covFn(t, flat, "fn", "f1", "reach")["ghost"] = map[string]any{"ops": []any{"x"}}
	assert.DeepEqual(t, Recheck(root, flat), []Violation(nil))
}

func TestTheKernelReadsTheKindASiblingNames(t *testing.T) {
	v := covVocab{fnAttrs: []*engine.Attribute{
		engine.String(engine.Key("pick", "kind"), engine.Path("pick", "kind")),
		engine.String(engine.Key("pick", "name"), engine.Path("pick", "name"), engine.Ref("", engine.KindFrom(engine.Key("pick", "kind")))),
	}}
	flat, _, err := covCompile(t, v, covWith(covProject, map[string]string{
		"/fn/a.yaml": "id: f1\npick:\n    kind: db\n    name: orders\n",
	}))
	assert.NilError(t, err)
	pick := covFn(t, flat, "fn", "f1", "pick")
	assert.Equal(t, pick["name"], "d1")
	assert.DeepEqual(t, Recheck(v.root(), flat), []Violation(nil))

	pick["kind"] = "fn"
	got := Recheck(v.root(), flat)
	assert.DeepEqual(t, violated(got), []string{"reference fn/f1/pick/name"})
	assert.Assert(t, strings.Contains(got[0].Detail, "is a db, not a fn"), got[0].Detail)

	pick["kind"] = ""
	got = Recheck(v.root(), flat)
	assert.Assert(t, strings.Contains(got[0].Detail, "points into no kind"), got[0].Detail)
}

// An entry a resource that holds no resources files under a kind's key is an entry:
// with no identity validator every label would otherwise pass for a resource held.
func TestAnEntryUnderAKindsKeyIsResolvedWhereNothingIsHeld(t *testing.T) {
	v := covVocab{fnExtra: []any{engine.Nested(
		engine.DefineGroup("db", engine.DefineIter([]*engine.Attribute{engine.String("store", engine.Ref("db"))})),
	)}}
	flat, _, err := covCompile(t, v, covWith(covProject, map[string]string{
		"/fn/a.yaml": "id: f1\ndb:\n    main:\n        store: orders\n",
	}))
	assert.NilError(t, err)
	entry := covFn(t, flat, "fn", "f1", "db", "main")
	assert.Equal(t, entry["store"], "d1")

	entry["store"] = "ghost"
	assert.DeepEqual(t, violated(Recheck(v.root(), flat)), []string{"reference fn/f1/db/main/store"})

	_, _, err = covCompile(t, v, covWith(covProject, map[string]string{
		"/fn/a.yaml": "id: f1\ndb:\n    main:\n        store: ghost\n",
	}))
	assert.ErrorContains(t, err, "ghost")
}

func TestTheKernelRefusesAnIdentityHeldTwice(t *testing.T) {
	root, flat := compiledEdges(t)
	covFn(t, flat, "space", "s1", "db")["d1"] = map[string]any{"name": "again"}
	got := Recheck(root, flat)
	assert.DeepEqual(t, violated(got), []string{"identity space/s1/db/d1"})
}

func TestTheKernelRefusesANamelessResource(t *testing.T) {
	root, flat := compiledEdges(t)
	delete(covFn(t, flat, "db", "d1"), "name")
	got := Recheck(root, flat)
	// the walk leaves it out, so what referenced it names nothing too
	assert.Equal(t, violated(got)[0], "identity db/d1")
}

func TestTheKernelRefusesAResourceFiledUnderWhatIsNotAnIdentity(t *testing.T) {
	root, flat := restrictionRoot(), restrictionObject()
	object := flat[ObjectKey].(map[string]any)
	object["fn"].(map[string]any)["orders"] = map[string]any{"name": "x"}
	object["db"].(map[string]any)["QmD9"] = "not a resource"
	assert.DeepEqual(t, violated(Recheck(root, flat)), []string{"identity db/QmD9", "identity fn/orders"})
}

func TestARestrictionsIndexNamesNothingItDropped(t *testing.T) {
	root, from := restrictionRoot(), restrictionObject()
	out := restrict(root, from, func(id string) bool { return id != "QmF2" })
	assert.DeepEqual(t, RecheckRestriction(root, from, out), []Violation(nil))

	index := out[IndexesKey].(map[string]any)
	index["roots/QmP/fn/b/links"] = []string{"branches/main/roots/QmP/fn/QmF2"}
	index["roots/QmP/fn/z/links"] = []string{"branches/main/roots/QmP/fn/QmZZ"}
	got := RecheckRestriction(root, from, out)
	// what never was held is not the restriction's
	assert.DeepEqual(t, violated(got), []string{"index roots/QmP/fn/b/links"})
	assert.Assert(t, strings.Contains(got[0].Detail, `"QmF2" names a fn this object no longer holds`), got[0].Detail)
	// a compile's own check reads no index
	assert.DeepEqual(t, Recheck(root, out), []Violation(nil))
}

func TestARestrictionThatDropsWhatItsKeptResourcesReferenceIsRefused(t *testing.T) {
	root, flat := compiledEdges(t)
	_, err := Restrict(root, flat, func(id string) bool { return id != "d1" })
	assert.Assert(t, errors.Is(err, ErrIncoherent), "%v", err)
	var inc *IncoherentError
	assert.Assert(t, errors.As(err, &inc))
	assert.Equal(t, inc.Violations[0].Rule, RuleReference)
	assert.Assert(t, strings.Contains(err.Error(), "fn/f1/store"), err.Error())
}

func TestIncoherentIsRecheckAsAnError(t *testing.T) {
	root, flat := compiledEdges(t)
	assert.NilError(t, incoherent(root, flat))
	covFn(t, flat, "fn", "f1")["store"] = "ghost"
	err := incoherent(root, flat)
	assert.Assert(t, errors.Is(err, ErrIncoherent))
	assert.Equal(t, err.Error(), "the compiled object is incoherent:\n  reference: fn/f1/store: \"ghost\" names nothing in this object")
}
