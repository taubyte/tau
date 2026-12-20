package gen

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

// Where a field's value sits in a compiled object. The struct model is for editing
// authored config; a reader of a compiled object needs the path, and the two differ
// where a matcher captures a branch: `object: {size: 1GB}` compiles to `{type:
// "object", size: 1000000000}`. The attribute's Segments, Captures and Path, whose
// finite matchers enumerate, say all of it.

// Located is one field of a kind, as a reader of a compiled object needs it.
type Located struct {
	// Key is the compiled key, one level per segment. This is where the value
	// IS, which is what a reader addresses.
	Key []string

	// Authored is where the value was WRITTEN, with a matcher rendered as its
	// alternatives. It differs from Key wherever a branch was captured, and it
	// is carried so a generated reader can explain itself.
	Authored []string

	// Branch is the alternatives this field lives under, empty when it is
	// unconditional. `size` on a storage is under object OR streaming; reading
	// it without knowing that is reading one store's size as another's.
	Branch []string

	// Captures marks the attribute that RECORDS which branch was taken — the
	// discriminator a reader switches on.
	Captures bool

	// Read is the Resource accessor that decodes this value.
	Read string

	// Required is the vocabulary's, carried so a renderer can tell an absent
	// value from one that cannot be absent.
	Required bool

	// Defaulted marks a field the compiler fills in when the author did not.
	// Its presence in a compiled object says nothing about what was written.
	Defaulted bool

	// Enum is the closed set of values the field may hold — an InSet(), or the
	// branches a captured Either() records.
	Enum []string

	// Written marks a default the compiler always writes where it applies: one that
	// is not the empty value, so a compiled object without it is missing it.
	Written bool

	// Ref is what the field references, when it is a reference.
	Ref *engine.RefSpec

	// Switch marks a captured branch the compile refuses untaken wherever Opens, the
	// block it is written in, is: always, when Opens is empty and the block is the
	// holder itself.
	Switch bool
	Opens  []string

	// RequiredWhen and DefaultWhen are the conditions under which the field is
	// required, or its default written.
	RequiredWhen, DefaultWhen *Condition

	// Within is the blocks between the field and what holds it, when they are blocks
	// a document writes or leaves out as a whole: the field exists only with them.
	Within []string
}

// Condition is a sibling's value deciding something about a field: it holds when the
// sibling at Key holds one of In, or, with In empty, holds anything.
type Condition struct {
	Key []string
	In  []string
}

// locatedRules is everything about a field the kernel checks, but its set of values.
type locatedRules struct {
	Required, Written, Switch bool
	Ref                       *engine.RefSpec
	Opens, Within             []string
	RequiredWhen, DefaultWhen *Condition
}

func (l Located) rules() locatedRules {
	return locatedRules{l.Required, l.Written, l.Switch, l.Ref, l.Opens, l.Within, l.RequiredWhen, l.DefaultWhen}
}

// Path is the compiled key, joined — the attribute's own identity.
func (l Located) Path() string { return strings.Join(l.Key, "/") }

// Locations is every field of a kind, sorted by compiled key. It stops at kinds the
// node contains (a top-level group is a kind it holds, not a field it has) and at
// nested groups (`ports`, `transformers`), which Groups answers.
func Locations(root []*engine.Node, kind string) []Located {
	iter := engine.KindOf(root, kind)
	if iter == nil {
		return nil
	}
	fields, _ := shapeOf(iter, heldKinds(root))
	return fields
}

// Group is a nested group a node declares: entries keyed by name (`ports`) or
// held in order (`transformers`), each one carrying Fields and Groups of its own.
type Group struct {
	// Key is the group's own key in the compiled object.
	Key string

	// List marks a sequence: the entries are ordered and have no names.
	List bool

	// Required marks a group that must hold an entry.
	Required bool

	// At is the blocks the group sits under, from its owner: `build` for a package's
	// `build: {steps: [...]}`. Empty for a group at the owner's own root.
	At []string

	Fields []Located
	Groups []Group
}

// Groups is every nested group a kind declares, sorted by key.
func Groups(root []*engine.Node, kind string) []Group {
	iter := engine.KindOf(root, kind)
	if iter == nil {
		return nil
	}
	_, groups := shapeOf(iter, heldKinds(root))
	return groups
}

// named is a set of group names, a child held when its name is in it.
type named map[string]bool

func (n named) Holds(c *engine.Node) bool { return n[childName(c)] }

func heldKinds(root []*engine.Node) named {
	held := named{}
	for _, g := range root {
		if name, ok := g.Match.(string); ok {
			held[name] = true
		}
	}
	return held
}

// shapeOf is a node's own fields, and the nested groups beside them: a block is more
// fields of its holder, one key down, and a group with an iterator is entries.
func shapeOf(node *engine.Node, held engine.Holds) ([]Located, []Group) {
	levels := shapeLevels{}
	for f := range engine.FieldsOf(node, held) {
		if f.Attribute.Name != "" {
			levels.add(f)
		}
	}
	top := levels[nil]
	if top == nil {
		return nil, nil
	}
	return sortedFields(top.fields), levels.groups(top)
}

// shapeLevel is one level of a shape: the node's own fields, or one group's entries'.
type shapeLevel struct {
	seen   map[string]bool
	fields []Located
	groups []*engine.Entries
}

// shapeLevels is each level of a shape by its group, nil for the node's own.
type shapeLevels map[*engine.Entries]*shapeLevel

func (s shapeLevels) at(e *engine.Entries) *shapeLevel {
	if l, ok := s[e]; ok {
		return l
	}
	l := &shapeLevel{seen: map[string]bool{}}
	s[e] = l
	if e != nil {
		parent := s.at(e.In)
		parent.groups = append(parent.groups, e)
	}
	return l
}

func (s shapeLevels) add(f engine.DocField) {
	l := s.at(f.In)
	key := strings.Join(append(append([]string(nil), f.At...), f.Attribute.Name), "\x00")
	if l.seen[key] {
		return
	}
	l.seen[key] = true
	loc := locate(f.Attribute)
	besides(&loc, f)
	for i := len(f.At) - 1; i >= 0; i-- {
		loc = under(f.At[i], loc)
	}
	l.fields = append(l.fields, loc)
}

func (s shapeLevels) groups(l *shapeLevel) []Group {
	var out []Group
	for _, e := range l.groups {
		sub := s[e]
		out = append(out, Group{Key: e.Name(), List: e.Group.Sequence, Required: e.Group.Required, At: e.At, Fields: sortedFields(sub.fields), Groups: s.groups(sub)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path() < out[j].Path() })
	return out
}

func sortedFields(fields []Located) []Located {
	sort.Slice(fields, func(i, j int) bool { return fields[i].Path() < fields[j].Path() })
	return fields
}

// Path is where the group sits from its owner, its blocks and its key, joined.
func (g Group) Path() string { return strings.Join(append(append([]string(nil), g.At...), g.Key), "/") }

// under is a block's field addressed from the node holding the block.
func under(block string, l Located) Located {
	l.Key = append([]string{block}, l.Key...)
	l.Authored = append([]string{block}, l.Authored...)
	return l
}

// keyOf is an attribute's compiled key from the node declaring it.
func keyOf(a *engine.Attribute) []string {
	if len(a.Segments) == 0 {
		return []string{a.Name}
	}
	return append([]string(nil), a.Segments...)
}

func locate(a *engine.Attribute) Located {
	l := Located{
		Key:      keyOf(a),
		Captures: a.Captures,
		Required: a.Required,
		Read:     readerFor(a),

		Defaulted: a.Default != nil,
		Written:   a.Default != nil && !reflect.ValueOf(a.Default).IsZero(),
	}
	if v := reflect.ValueOf(a.Default); v.IsValid() && (v.Kind() == reflect.Slice || v.Kind() == reflect.Map) && v.Len() == 0 {
		l.Written = false
	}
	if enum, ok := engine.EnumOf(a); ok {
		l.Enum = append([]string(nil), enum...)
	}
	if ref, ok := engine.RefOf(a); ok {
		l.Ref = &ref
	}

	for _, p := range a.Path {
		switch v := p.(type) {
		case string:
			l.Authored = append(l.Authored, v)
		default:
			// A FINITE MATCHER ENUMERATES. One that does not is a location this
			// cannot address, and saying so is better than emitting a reader
			// that looks at the wrong place.
			if m, ok := v.(interface{ Values() []string }); ok {
				l.Branch = m.Values()
				l.Authored = append(l.Authored, "{"+strings.Join(l.Branch, "|")+"}")
				continue
			}
			l.Authored = append(l.Authored, "*")
		}
	}
	if len(l.Authored) == 0 {
		l.Authored = append([]string(nil), l.Key...)
	}
	if l.Captures && len(l.Enum) == 0 {
		// THE BRANCH TAKEN IS THE VALUE, so the branches are the set.
		l.Enum = append([]string(nil), l.Branch...)
	}
	return l
}

// besides fills in what a field reads off the attributes declared beside it: the
// siblings its conditions name, and the one recording the branch it lives under. Keys
// are from the same holder as the field's own, before a block's key is put in front.
func besides(l *Located, f engine.DocField) {
	at := func(a *engine.Attribute) []string { return append(append([]string(nil), f.At...), keyOf(a)...) }
	l.Within = append([]string(nil), f.At...)
	condition := func(annotation string) *Condition {
		spec, ok := engine.Annotation[engine.ConditionSpec](f.Attribute, annotation)
		if !ok {
			return nil
		}
		sib := attributeNamed(f.Holder, spec.Field)
		if sib == nil {
			panic(fmt.Sprintf("tcc-gen: %s's %s names %q, which is declared nowhere beside it", f.Attribute.Name, annotation, spec.Field))
		}
		return &Condition{Key: at(sib), In: append([]string(nil), spec.In...)}
	}
	l.RequiredWhen, l.DefaultWhen = condition("requiredWhen"), condition("defaultWhen")
	// A FIELD UNDER A BRANCH IS NOT GATED BY IT: the compile reads it under whichever was
	// taken, and refuses a required one absent whatever that was.
	if !l.Captures {
		return
	}
	// A CAPTURED BRANCH IS TAKEN wherever its block is written: the compile refuses one
	// with no key. Its block is its plain segments, the last a branch.
	path := f.Attribute.Path
	if len(path) == 0 {
		return
	}
	if _, ok := path[len(path)-1].(engine.FiniteMatcher); !ok {
		return
	}
	block := make([]string, 0, len(path)-1)
	for _, seg := range path[:len(path)-1] {
		plain, ok := seg.(string)
		if !ok {
			return
		}
		block = append(block, plain)
	}
	// Written at the holder's own level, its block is the holder wherever it compiles to;
	// written in a block, that block must be where it is kept.
	key := keyOf(f.Attribute)
	if len(block) > 0 && !slices.Equal(block, key[:len(key)-1]) {
		panic(fmt.Sprintf("tcc-gen: %s captures the branch under %v and is kept at %v", f.Attribute.Name, block, key))
	}
	l.Switch, l.Opens = true, append(append([]string(nil), f.At...), block...)
}

func attributeNamed(n *engine.Node, name string) *engine.Attribute {
	if n == nil {
		return nil
	}
	for _, a := range n.Attributes {
		if a != nil && a.Name == name {
			return a
		}
	}
	return nil
}

func subset(of, in []string) bool {
	for _, v := range of {
		if !contains(in, v) {
			return false
		}
	}
	return true
}

// readerFor is the Resource method that decodes this attribute.
//
// THE SCALAR WINS WHERE THERE IS ONE. A Duration and a Bytes both compile to a
// number, and reading them as one would hand a caller nanoseconds where it
// wanted a duration — the vocabulary's own codec says which.
func readerFor(a *engine.Attribute) string {
	if sc, ok := engine.ScalarOf(a); ok {
		switch strings.ToLower(sc.ID) {
		case "duration":
			return "Duration"
		case "bytes":
			return "Int"
		}
	}
	switch a.Type {
	case engine.TypeStringSlice:
		return "Strings"
	case engine.TypeBool:
		return "Bool"
	case engine.TypeInt:
		return "Int"
	case engine.TypeFloat:
		return "Float"
	default:
		return "String"
	}
}

// childName is a node's group name, or "" for one that is not a group.
func childName(n *engine.Node) string {
	if n == nil {
		return ""
	}
	name, _ := n.Match.(string)
	return name
}
