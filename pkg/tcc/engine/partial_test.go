package engine

import "testing"

// A tiny DSL: one resource "widgets" with an enum field kind and a plain field
// note (no validator).
func partialRoot() []*Node {
	return []*Node{
		DefineGroup("widgets", DefineIter([]*Attribute{
			String("kind", Path("spec", "kind"), InSet("a", "b", "c")),
			String("note"),
		})),
	}
}

func TestValidateField(t *testing.T) {
	root := partialRoot()

	if err := ValidateField(root, "widgets", []string{"spec", "kind"}, "b"); err != nil {
		t.Errorf("valid enum value should pass: %v", err)
	}
	if err := ValidateField(root, "widgets", []string{"spec", "kind"}, "z"); err == nil {
		t.Error("invalid enum value should fail")
	}
	// a known field with no validator is valid (unconstrained), not an error
	if err := ValidateField(root, "widgets", []string{"note"}, "anything"); err != nil {
		t.Errorf("unvalidated known field should pass: %v", err)
	}
	// but an unknown field path / group is reported as unknown, not silently OK
	if err := ValidateField(root, "widgets", []string{"nope"}, "x"); err == nil {
		t.Error("unknown field should error")
	}
	if err := ValidateField(root, "ghost", []string{"kind"}, "z"); err == nil {
		t.Error("unknown group should error")
	}
}

func TestValidatedFields(t *testing.T) {
	got := ValidatedFields(partialRoot(), "widgets")
	if len(got) != 1 {
		t.Fatalf("want 1 validated field (kind), got %d", len(got))
	}
	if len(got[0].Path) != 2 || got[0].Path[0] != "spec" || got[0].Path[1] != "kind" {
		t.Errorf("unexpected path %v", got[0].Path)
	}
	if got[0].Validate("z") == nil {
		t.Error("returned validator should reject an out-of-set value")
	}
}

func switchRoot() []*Node {
	return []*Node{
		DefineGroup("doors", DefineIter([]*Attribute{
			String("kind", Path("to", Either("room", "hall")), Captures()),
			String("target", Path("to", Either("room", "hall"), "name")),
			String("note", Path("about", "note")),
		})),
	}
}

func TestAFieldUnderASwitchIsAddressable(t *testing.T) {
	root := switchRoot()
	for _, branch := range []string{"room", "hall"} {
		if a, _ := FieldAt(root, "doors", []string{"to", branch, "name"}); a == nil || a.Name != "target" {
			t.Errorf("to/%s/name: got %v", branch, a)
		}
	}
	if a, _ := FieldAt(root, "doors", []string{"to", "attic", "name"}); a != nil {
		t.Errorf("a branch the switch does not have matched %s", a.Name)
	}
	if got := AuthoredPath(GroupAttribute(root, "doors", "note")); len(got) != 2 || got[0] != "about" || got[1] != "note" {
		t.Errorf("AuthoredPath(note) = %v", got)
	}
	if got := AuthoredPath(GroupAttribute(root, "doors", "kind")); got != nil {
		t.Errorf("a switch's path is no plain path, got %v", got)
	}
	if GroupAttribute(root, "doors", "ghost") != nil {
		t.Error("an attribute the group lacks")
	}
}

func TestScopeOf(t *testing.T) {
	for _, c := range [][3]string{
		{"", "", ""},
		{"shop", "", "shop"},
		{"shop", "/", ""},
		{"shop/eu", "/billing", "billing"},
		{"shop", "/billing/", "billing"},
		{"", "eu", "eu"},
		{"shop", "eu", "shop/eu"},
	} {
		if got := ScopeOf(c[0], c[1]); got != c[2] {
			t.Errorf("ScopeOf(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}

func TestRefPath(t *testing.T) {
	for _, c := range [][4]string{
		{"", "orders", "", "orders"},
		{"shop", "orders", "shop", "orders"},
		{"shop", "/orders", "", "orders"},
		{"shop", "eu/orders", "shop/eu", "orders"},
		{"shop/eu", "/billing/books", "billing", "books"},
		{"", "eu/orders", "eu", "orders"},
	} {
		scope, name := RefPath(c[0], c[1])
		if scope != c[2] || name != c[3] {
			t.Errorf("RefPath(%q, %q) = %q, %q; want %q, %q", c[0], c[1], scope, name, c[2], c[3])
		}
	}
}
