package gen

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// The kernel's guard: every declaration the kernel can check, read off the DSL with
// the engine's own walk rather than the model the kernel is generated from, has an
// arm. A declaration with none is one nothing checks.

type declared struct{ rule, path string }

// declarations is every reference, closed set and requirement of the lowered schema,
// by the rule that checks it and the field's key from what holds it.
func declarations(t *testing.T) (root *engine.Node, out []declared) {
	t.Helper()
	root = interp.LoweredRoot(schema.CompileRoot())
	idField, _ := engine.IdentityOf(root)
	held := heldKinds(root.Children)
	for kind, iter := range engine.Kinds(root.Children) {
		for f := range engine.FieldsOf(iter, held) {
			a := f.Attribute
			if a.Name == "" {
				continue
			}
			path := strings.Join(append(append([]string(nil), f.At...), keyOf(a)...), "/")
			if ref, ok := engine.RefOf(a); ok && !ref.ByName {
				out = append(out, declared{ruleReference, path})
			}
			if _, ok := engine.EnumOf(a); ok || a.Captures {
				out = append(out, declared{ruleSet, path})
			}
			_, conditional := engine.Annotation[engine.ConditionSpec](a, "requiredWhen")
			// A number or a flag may be one its message cannot leave out, which has
			// nothing to check; a string or a list always can.
			text := readerFor(a) == "String" || readerFor(a) == "Strings"
			if (a.Required || conditional) && text && !(path == idField && f.In == nil && kind != rootKind) {
				out = append(out, declared{rulePresent, path})
			}
		}
	}
	return root, out
}

func TestEveryDeclarationTheKernelCanCheckHasAnArm(t *testing.T) {
	root, want := declarations(t)
	k, err := newKernelWire(root, v2Wire.Package)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.render(v2Wire); err != nil {
		t.Fatal(err)
	}
	var have []declared
	for _, a := range k.arms {
		have = append(have, declared{a.rule, a.loc.Path()})
	}
	var missing []string
	for _, d := range want {
		if !slices.Contains(have, d) {
			missing = append(missing, d.rule+" "+d.path)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Fatalf("declared and never checked:\n  %s", strings.Join(slices.Compact(missing), "\n  "))
	}
	if len(want) < 50 {
		t.Fatalf("only %d declarations found: the walk reads less than the schema says", len(want))
	}
}

func TestAConditionNamingNothingStopsTheGenerator(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a condition on a sibling nobody declares generated a kernel")
		}
	}()
	iter := engine.DefineIter([]*engine.Attribute{
		engine.String("id"),
		engine.String("size", engine.RequiredWhen("ghost", "x")),
	})
	for f := range engine.FieldsOf(iter, nil) {
		besides(new(Located), f)
	}
}

func TestOwnersSharingATypeShareItsClosedSets(t *testing.T) {
	shared := func(owner string, enum ...string) *typeDef {
		return &typeDef{key: "config", owners: []*typeDef{{name: owner}},
			members: []member{{name: "Mode", loc: &Located{Key: []string{"mode"}, Enum: enum}}}}
	}
	share(shared("A", "a", "b"), shared("B", "b", "a"))

	defer func() {
		if recover() == nil {
			t.Fatal("two owners allowing different values shared one check")
		}
	}()
	share(shared("A", "a"), shared("B", "b"))
}

func TestACapturedBranchIsTakenWhereverItsBlockIsWritten(t *testing.T) {
	iter := engine.DefineIter([]*engine.Attribute{
		engine.String("type", engine.Path(engine.Either("a", "b")), engine.Captures()),
		engine.String(engine.Key("probe", "kind"), engine.Path("probe", engine.Either("a", "b")), engine.Captures()),
		engine.String(engine.Key("target", "kind"), engine.Path(engine.Either("a", "b")), engine.Captures()),
		engine.String("size", engine.Path(engine.Either("a", "b"), "size")),
	})
	got := map[string]Located{}
	for f := range engine.FieldsOf(iter, nil) {
		l := locate(f.Attribute)
		besides(&l, f)
		got[l.Path()] = l
	}
	require.True(t, got["type"].Switch && len(got["type"].Opens) == 0, "the holder is always written")
	require.Equal(t, []string{"probe"}, got["probe/kind"].Opens)
	require.True(t, got["target/kind"].Switch && len(got["target/kind"].Opens) == 0, "written at the holder, kept under target")
	require.False(t, got["size"].Switch, "a field under a branch is not gated by it")
}

func TestACapturedBranchKeptElsewhereThanItsBlockStopsTheGenerator(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a branch whose block the compiled object does not have generated a kernel")
		}
	}()
	iter := engine.DefineIter([]*engine.Attribute{
		engine.String(engine.Key("other", "kind"), engine.Path("probe", engine.Either("a", "b")), engine.Captures()),
	})
	for f := range engine.FieldsOf(iter, nil) {
		l := locate(f.Attribute)
		besides(&l, f)
	}
}
