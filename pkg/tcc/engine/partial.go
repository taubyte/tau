package engine

import (
	"fmt"
	"slices"
	"strings"
)

// Partial validation runs a resource's single-value validators against one
// field or resource without a compile: the cheap path for live editing.
// Cross-element constraints (Ref existence, cross-scope references) need the whole
// config (Compiler.Validate).

// ValidatedField pairs a resource field's authored path with the single-value
// validator the DSL declared for it.
type ValidatedField struct {
	Path     []string
	Validate AttributeValidator
}

// ValidatedFields returns every field of resource group `group` in root that
// carries a single-value validator. Fields at a dynamic (Either/Key) path are
// skipped — they have no plain authored path a caller can address.
func ValidatedFields(root []*Node, group string) []ValidatedField {
	var out []ValidatedField
	for _, a := range groupAttributes(root, group) {
		if a.Validator == nil {
			continue
		}
		if p := fieldPath(a); p != nil {
			out = append(out, ValidatedField{Path: p, Validate: a.Validator})
		}
	}
	return out
}

// CheckFields returns the authored paths of every partial-checkable field of a
// resource group (dynamic Either/Key paths, which have no plain path, are skipped).
// Every addressable field is checkable: at minimum its declared type is enforced,
// and on top of that any single-value validator and reference existence. It is what
// a per-resource partial validation iterates.
func CheckFields(root []*Node, group string) [][]string {
	var out [][]string
	for _, a := range groupAttributes(root, group) {
		if p := fieldPath(a); p != nil {
			out = append(out, p)
		}
	}
	return out
}

type FieldRef struct {
	Path []string
	// AnyOf is every plain location the field may be authored at when its path
	// holds a finite matcher (object/size or streaming/size); AnyOf[0] == Path, nil
	// without a matcher.
	AnyOf [][]string
}

// RequiredField is a field whose absence the compiler rejects, and the condition
// under which that applies. When is nil for an unconditional Required(); for a
// RequiredWhen it names the sibling that decides, and the values that trigger it.
type RequiredField struct {
	FieldRef
	When   *FieldRef // the discriminator to read, nil when unconditional
	WhenIn []string  // ...required only if its value is one of these

	// WhenBranch: the discriminator has no value of its own, its path ending in a
	// finite matcher it Captures(), so its value is the key written under
	// WhenBranchAt:
	//
	//	build:                 # WhenBranchAt = ["build"]
	//	    commands:          # ...and the discriminator's value is "commands"
	//	        image: node:22
	//
	// When is nil then. WhenBranchAt may be empty, the branch sitting at the
	// resource's root, so test this bool, not its length.
	WhenBranch   bool
	WhenBranchAt []string

	// Opened: a switch no document has to write, until it writes the block the
	// branches go in (`kv: {}` names no engine). Switch is the switch's name.
	Opened []string
	Switch string

	// In is where the field's ENTRIES are, when it is a field of each entry of a group
	// or each element of a list (`build/steps`); its paths are then relative to one
	// entry. Empty for a field of the resource itself. List says the entries are a
	// list's elements, addressed by position.
	In   []string
	List bool

	// Claimed is every key under In that the holder's own fields declare, which is not
	// an entry: an agent's `model: {name: …}` is its own field beside the access group
	// of the same name.
	Claimed []string
}

// fieldPaths is every plain authored location of an attribute: each finite
// matcher segment multiplies into its values; an unbounded one (All) yields nil.
func fieldPaths(a *Attribute) [][]string {
	path := a.Path
	if len(path) == 0 {
		return [][]string{{a.Name}}
	}
	out := [][]string{{}}
	for _, seg := range path {
		var vals []string
		switch m := seg.(type) {
		case string:
			vals = []string{m}
		case FiniteMatcher:
			if vals = m.Values(); len(vals) == 0 {
				return nil // matches nothing: no enumerable location
			}
		default:
			return nil // unbounded matcher: not enumerable
		}
		next := make([][]string, 0, len(out)*len(vals))
		for _, prefix := range out {
			for _, v := range vals {
				next = append(next, append(append([]string{}, prefix...), v))
			}
		}
		out = next
	}
	return out
}

// RequiredFields returns a resource group's required fields with the condition
// governing each: a missing field has no value, so a loop over present values
// can never report it. A block's fields are the resource's, one key down; a group's
// or a list's are each entry's (In). A field at a dynamic path is skipped, and so is
// anything inside an entry's own groups.
func RequiredFields(root []*Node, group string) []RequiredField {
	var out []RequiredField
	for f := range FieldsOf(KindOf(root, group), ownDocument{}) {
		switch {
		case f.In == nil:
			if rf, ok := requiredOf(f.Attribute, f.Holder.Attributes, f.At, nil, false); ok {
				out = append(out, rf)
			}
		case f.In.In == nil && len(f.At) == 0:
			e := f.In
			if rf, ok := requiredOf(f.Attribute, f.Holder.Attributes, nil, append(slices.Clone(e.At), e.Name()), e.Group.Sequence); ok {
				rf.Claimed = claimedAt(e.Holder.Attributes, e.Name())
				out = append(out, rf)
			}
		}
	}
	return out
}

// ownDocument holds every child not written in the resource's own document.
type ownDocument struct{}

func (ownDocument) Holds(c *Node) bool { return !c.Nested }

// claimedAt is every key under key that one of the holder's own fields declares.
func claimedAt(holder []*Attribute, key string) []string {
	var out []string
	for _, a := range holder {
		for _, p := range fieldPaths(a) {
			if len(p) > 1 && p[0] == key && !slices.Contains(out, p[1]) {
				out = append(out, p[1])
			}
		}
	}
	return out
}

// requiredOf is a's required field, if it is one: addressed through prefix (its
// blocks), and filed under in when it is a field of a group's or a list's entries.
// siblings is the attributes declared beside a, where a condition's discriminator is.
func requiredOf(a *Attribute, siblings []*Attribute, prefix, in []string, list bool) (RequiredField, bool) {
	under := func(p []string) []string { return append(append([]string{}, prefix...), p...) }
	cond, conditional := a.Meta["requiredWhen"].(ConditionSpec)
	block, _, opens := branchPrefix(a)
	opens = opens && len(block) > 0 && !a.Required && !conditional
	if !a.Required && !conditional && !opens {
		return RequiredField{}, false
	}
	paths := fieldPaths(a)
	if paths == nil {
		return RequiredField{}, false
	}
	rf := RequiredField{FieldRef: FieldRef{Path: under(paths[0])}, In: in, List: list}
	if len(paths) > 1 {
		for _, p := range paths {
			rf.AnyOf = append(rf.AnyOf, under(p))
		}
	}
	if opens {
		rf.Opened, rf.Switch = under(block), a.Name
		return rf, true
	}
	if !conditional {
		return rf, true
	}
	// Resolve the discriminator's NAME to its authored path here, where the
	// attribute list is in hand — a consumer holding only paths could not do it
	// without guessing.
	sib := attrByName(siblings, cond.Field)
	if sib == nil {
		return RequiredField{}, false
	}
	rf.WhenIn = cond.In
	if sp := fieldPath(sib); sp != nil {
		rf.When = &FieldRef{Path: under(sp)}
	} else if at, branches, ok := branchPrefix(sib); ok {
		// A CAPTURED BRANCH: the discriminator has no value of its own, its value
		// is the key under this prefix. Set at all is one of its branches written,
		// not any key at all.
		rf.WhenBranch, rf.WhenBranchAt = true, under(at)
		if len(rf.WhenIn) == 0 {
			rf.WhenIn = branches
		}
	} else {
		return RequiredField{}, false
	}
	return rf, true
}

// branchPrefix is the path under which a captured discriminator's value is the
// key, and the keys it may be: plain segments, then one finite matcher, then
// nothing, as in `String(Key("build","kind"), Path("build", Either(ways...)), Captures())`.
func branchPrefix(a *Attribute) ([]string, []string, bool) {
	if !a.Captures || len(a.Path) == 0 {
		return nil, nil, false
	}

	prefix := make([]string, 0, len(a.Path)-1)
	for i, seg := range a.Path {
		if i == len(a.Path)-1 {
			m, ok := seg.(FiniteMatcher)
			if !ok {
				return nil, nil, false
			}
			return prefix, m.Values(), true
		}
		plain, ok := seg.(string)
		if !ok {
			return nil, nil, false
		}
		prefix = append(prefix, plain)
	}
	return nil, nil, false
}

func attrByName(attrs []*Attribute, name string) *Attribute {
	for _, a := range attrs {
		if a.Name == name {
			return a
		}
	}
	return nil
}

// ValidateField runs one field's single-value validator against value: an
// unknown field (no attribute at that plain path, including a dynamic one) is an
// error; a known field with no validator is nil. The value is first checked
// against the field's declared type, then handed to the validator as the compile
// would: a decoded yaml sequence as []string, a scalar in its declared type. A
// mapping at a key the group declares fields beneath is that block, validated at
// its own leaves.
func ValidateField(root []*Node, group string, field []string, value any) error {
	if _, isBlock := value.(map[string]any); isBlock && heads(root, group, field) {
		return nil
	}
	a, element := matchField(root, group, field)
	if a == nil {
		return fmt.Errorf("unknown field %q on %q", strings.Join(field, "/"), group)
	}
	if err := checkType(a, element, value); err != nil {
		return err
	}
	if a.Validator == nil {
		return nil
	}
	return a.Validator(asDeclared(a.Type, element, value))
}

// RootDocument is root's own document as the field functions take a group: one group,
// named "", holding root's attributes, which no group of root's holds.
func RootDocument(root *Node) []*Node {
	return []*Node{{Match: "", Children: []*Node{{Attributes: root.Attributes}}}}
}

// heads reports whether group declares fields beneath field.
func heads(root []*Node, group string, field []string) bool {
	for _, f := range CheckFields(root, group) {
		if len(f) > len(field) && slices.Equal(f[:len(field)], field) {
			return true
		}
	}
	return false
}

// asDeclared is a value checkType accepted, in the Go type the compile reads its
// field as. One element of a list is the list holding it.
func asDeclared(t Type, element bool, value any) any {
	if value == nil {
		return nil
	}
	if element {
		s, _ := asDeclared(TypeString, false, value).(string)
		return []string{s}
	}
	if raw, ok := value.([]any); ok && t == TypeStringSlice {
		out := make([]string, len(raw))
		for i, e := range raw {
			out[i] = e.(string)
		}
		return out
	}
	if c, ok := coerceScalar(value, t); ok {
		return c
	}
	return value
}

// checkType enforces an attribute's declared type. element is true when addressing
// one item of a list field (e.g. items/0), whose value must be a scalar string,
// not the list. A nil value (an absent/cleared field) is not type-checked here.
func checkType(a *Attribute, element bool, value any) error {
	if value == nil {
		return nil
	}
	if element { // one element of a StringSlice
		return wantString(a, value)
	}
	switch a.Type {
	case TypeBool:
		if _, ok := value.(bool); !ok {
			return typeErr(a, "boolean", value)
		}
	case TypeInt:
		// isInteger covers every whole-number kind, so this cannot drift out of
		// step with what coerceScalar will render for a string field.
		if !isInteger(value) && !convertible(value, TypeInt) {
			return typeErr(a, "integer", value)
		}
	case TypeStringSlice:
		if !isStringList(value) {
			return typeErr(a, "array of strings", value)
		}
	default: // TypeString (incl. Duration/Bytes, authored as strings)
		return wantString(a, value)
	}
	return nil
}

func wantString(a *Attribute, value any) error {
	if _, ok := value.(string); ok {
		return nil
	}
	// An unquoted number is still a string field's value — YAML inferred a type
	// from notation, the DSL declares meaning. A bool is not: that is a mistake
	// about the field, not a way of writing it.
	if convertible(value, TypeString) {
		return nil
	}
	return typeErr(a, "string", value)
}

// isStringList reports whether value is a list ([]string or []any) whose every
// element is a string. An empty list is valid; a bare string is not a list.
func isStringList(value any) bool {
	switch t := value.(type) {
	case []string:
		return true
	case []any:
		for _, e := range t {
			if _, ok := e.(string); !ok {
				return false
			}
		}
		return true
	}
	return false
}

func typeErr(a *Attribute, want string, value any) error {
	return fmt.Errorf("field %q expects %s, got %T", a.Name, want, value)
}

// fieldPath is an attribute's plain authored path (its Path, or its bare name);
// nil if any segment is dynamic (Either/All).
func fieldPath(a *Attribute) []string {
	if len(a.Path) == 0 {
		return []string{a.Name}
	}
	return plainStrings(a.Path)
}

func plainStrings(path []StringMatch) []string {
	out := make([]string, 0, len(path))
	for _, p := range path {
		s, ok := p.(string)
		if !ok {
			return nil
		}
		out = append(out, s)
	}
	return out
}

func fieldPathEq(a, b []string) bool {
	if a == nil || len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
