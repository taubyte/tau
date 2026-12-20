package interp

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

// The kernel rechecks what the compile's mechanisms produced, from the schema's
// declarations alone. Each rule is one mechanism's postcondition, so a violation names
// the mechanism that broke. It reads with the generic readers and repeats none of a
// mechanism's decisions.

// ErrIncoherent is a compiled object the kernel refuses: a mechanism produced something
// the schema says it cannot.
var ErrIncoherent = errors.New("the compiled object is incoherent")

// Rule names the mechanism whose postcondition a violation breaks.
type Rule string

const (
	// RuleIdentity is the instance walk's: every entry of a resource or scope group is
	// filed under an identity, carries a name, and no identity is held twice.
	RuleIdentity Rule = "identity"
	// RuleReference is reference resolution's: every reference rewritten to an identity
	// names an instance of the kind it points into, in this object.
	RuleReference Rule = "reference"
	// RuleIndex is a restriction's: no index segment names an instance the
	// restriction dropped.
	RuleIndex Rule = "index"
)

// Violation is one broken postcondition: which rule, where, and what was found.
type Violation struct {
	Rule   Rule
	At     string
	Detail string
}

func (v Violation) String() string { return string(v.Rule) + ": " + v.At + ": " + v.Detail }

// IncoherentError carries every violation the kernel found, sorted.
type IncoherentError struct{ Violations []Violation }

func (e *IncoherentError) Error() string {
	lines := make([]string, len(e.Violations))
	for i, v := range e.Violations {
		lines[i] = v.String()
	}
	return ErrIncoherent.Error() + ":\n  " + strings.Join(lines, "\n  ")
}

func (e *IncoherentError) Unwrap() error { return ErrIncoherent }

// Recheck is every violation in flat, the compiled object or the tree under its
// ObjectKey, against root, the shape it was compiled to.
func Recheck(root *engine.Node, flat map[string]any) []Violation {
	return recheck(root, flat).sorted()
}

// RecheckRestriction is Recheck of out, a restriction of from, and of its index: no
// segment names an instance from held and out dropped.
func RecheckRestriction(root *engine.Node, from, out map[string]any) []Violation {
	k := recheck(root, out)
	if indexes, ok := out[IndexesKey].(map[string]any); ok {
		k.index(indexes, held(root, from))
	}
	return k.sorted()
}

func recheck(root *engine.Node, flat map[string]any) *kernel {
	w := newInstanceWalk(root).recording()
	tree := treeOf(flat)
	w.walk(tree, "", "", nil)
	w.heldTwice()
	k := &kernel{root: root, idField: w.idField, containers: w.containers, kindOf: kindsOf(w.out), out: w.skipped}
	k.references(tree, "")
	return k
}

func (k *kernel) sorted() []Violation {
	slices.SortFunc(k.out, func(a, b Violation) int {
		return cmp.Or(cmp.Compare(a.Rule, b.Rule), cmp.Compare(a.At, b.At), cmp.Compare(a.Detail, b.Detail))
	})
	return k.out
}

// treeOf is the compiled tree: under ObjectKey, or flat itself.
func treeOf(flat map[string]any) map[string]any {
	if inner, ok := flat[ObjectKey].(map[string]any); ok {
		return inner
	}
	return flat
}

// kindsOf is each identity among instances and the group holding it, first seen first.
func kindsOf(instances []Instance) map[string]string {
	out := make(map[string]string, len(instances))
	for _, in := range instances {
		if _, ok := out[in.ID]; !ok {
			out[in.ID] = in.Kind
		}
	}
	return out
}

// held is every identity flat holds.
func held(root *engine.Node, flat map[string]any) map[string]string {
	w := newInstanceWalk(root)
	w.walk(treeOf(flat), "", "", nil)
	return kindsOf(w.out)
}

// incoherent is Recheck as an error, nil when there is nothing to say.
func incoherent(root *engine.Node, flat map[string]any) error {
	return asError(Recheck(root, flat))
}

// incoherentRestriction is RecheckRestriction as an error.
func incoherentRestriction(root *engine.Node, from, out map[string]any) error {
	return asError(RecheckRestriction(root, from, out))
}

func asError(v []Violation) error {
	if len(v) > 0 {
		return &IncoherentError{Violations: v}
	}
	return nil
}

type kernel struct {
	root       *engine.Node
	idField    string
	containers map[string]bool
	// kindOf is every identity the object holds and the group holding it.
	kindOf map[string]string
	out    []Violation
}

func (k *kernel) report(rule Rule, at, format string, args ...any) {
	k.out = append(k.out, Violation{Rule: rule, At: at, Detail: fmt.Sprintf(format, args...)})
}

// references walks one scope's resources, their blocks and the entries of the groups
// they declare for themselves: everywhere the compile rewrites a reference to an
// identity. A key and a list element are followed, never rewritten, so neither is read.
func (k *kernel) references(scope map[string]any, at string) {
	for _, g := range k.root.Children {
		group, _ := g.Match.(string)
		instances, ok := scope[group].(map[string]any)
		if group == "" || !ok || len(g.Children) == 0 || g.Sequence {
			continue
		}
		iter := g.Children[0]
		for id, v := range instances {
			fields, ok := v.(map[string]any)
			if !ok || !keyedByIdentity(iter, k.idField, id) {
				continue
			}
			where := joinScope(at, group+"/"+id)
			k.referencesIn(fields, iter, where, k.containers[group])
			if k.containers[group] {
				k.references(fields, where)
			}
		}
	}
}

// referencesIn checks one holder: a resource, a block of one, or an entry. scope is
// whether it holds resources too, which only a container does.
func (k *kernel) referencesIn(fields map[string]any, n *engine.Node, at string, scope bool) {
	v := mapValues(fields)
	for _, ra := range collectRefAttrs(n.Attributes) {
		kind := ra.kind(v)
		ids, wellFormed := stringsOf(v.at(ra.segments))
		if !wellFormed {
			k.report(RuleReference, at+"/"+ra.name(), "holds %v, which is not an id", v.at(ra.segments))
		}
		for _, id := range ids {
			got, ok := k.kindOf[id]
			switch {
			case !ok:
				k.report(RuleReference, at+"/"+ra.name(), "%q names nothing in this object", id)
			case kind == "":
				k.report(RuleReference, at+"/"+ra.name(), "%q points into no kind", id)
			case got != kind:
				k.report(RuleReference, at+"/"+ra.name(), "%q is a %s, not a %s", id, got, kind)
			}
		}
	}
	for _, c := range ownGroups(n) {
		key, _ := c.Match.(string)
		switch {
		case key == "" || c.Sequence:
		case engine.IsBlock(c):
			if sub, ok := fields[key].(map[string]any); ok {
				k.referencesIn(sub, c, at+"/"+key, false)
			}
		case len(c.Children) > 0:
			entries, _ := fields[key].(map[string]any)
			for label, e := range entries {
				// a resource a container holds under a key its entries share is the
				// scope walk's
				if scope && heldUnder(k.root.Children, k.idField, key, label) {
					continue
				}
				if sub, ok := e.(map[string]any); ok {
					k.referencesIn(sub, c.Children[0], at+"/"+key+"/"+label, false)
				}
			}
		}
	}
}

// index checks that no segment of the index names an identity before held and this
// object does not: what the restriction dropped, it dropped from the index too.
func (k *kernel) index(indexes map[string]any, before map[string]string) {
	check := func(key, p string) {
		for seg := range strings.SplitSeq(p, "/") {
			if _, was := before[seg]; !was {
				continue
			}
			if _, is := k.kindOf[seg]; !is {
				k.report(RuleIndex, key, "%q names a %s this object no longer holds", seg, before[seg])
			}
		}
	}
	for key, val := range indexes {
		check(key, key)
		paths, _ := stringsOf(val)
		for _, p := range paths {
			check(key, p)
		}
	}
}

// stringsOf is a value the compile writes ids into, as the ids: one, or a list. It is
// not well formed when it, or an element of it, is anything but a string.
func stringsOf(v any) (ids []string, wellFormed bool) {
	switch v := v.(type) {
	case nil:
		return nil, true
	case string:
		if v == "" {
			return nil, true
		}
		return []string{v}, true
	case []string:
		return v, true
	case []any:
		out := make([]string, 0, len(v))
		wellFormed = true
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				wellFormed = false
			} else if s != "" {
				out = append(out, s)
			}
		}
		return out, wellFormed
	}
	return nil, false
}
