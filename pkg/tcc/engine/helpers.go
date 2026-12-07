package engine

import (
	"fmt"
	"slices"
	"strings"
)

// AKey is a compiled key with more than one segment — one level of the object per
// entry. Built with Key(...); an attribute whose key is a single segment is declared
// with a plain string, as it always was.
type AKey []string

// Key declares the key an attribute compiles to, in segments:
//
//	String(Key("execution", "call"))
//
// A key may never contain "/" (keys.go). It is authored at the same place unless
// Path(...) says otherwise.
func Key(segments ...string) AKey { return AKey(segments) }

// FieldName is how one term names another attribute: a plain key, or a nested
// one's segments joined. The engine writes that "/"; a vocabulary never does.
func FieldName[T string | AKey](field T) string {
	switch f := any(field).(type) {
	case string:
		return f
	case AKey:
		return strings.Join(f, "/")
	}
	return ""
}

func keyOf[T string | AKey](name T) (string, []string) {
	switch k := any(name).(type) {
	case string:
		mustNotSpellAPath("attribute", k)
		return k, nil
	case AKey:
		if len(k) == 0 {
			panic("Key() declares no segments")
		}
		for _, seg := range k {
			mustBeKey("attribute key segment", seg)
		}
		if len(k) == 1 {
			return k[0], nil
		}
		return strings.Join(k, "/"), k
	}
	panic("unreachable")
}

func defAttr[T string | AKey](name T, _type Type, options []Option) *Attribute {
	id, segments := keyOf(name)
	a := &Attribute{
		Name:     id,
		Segments: segments,
		Type:     _type,
	}

	for _, opt := range options {
		opt(a)
	}

	// Authored where it compiles unless Path says otherwise. Resolved here because
	// the strict key check reads Path before any document is opened.
	if len(a.Path) == 0 {
		a.Path = make([]StringMatch, 0, len(segments)+1)
		if len(segments) == 0 {
			a.Path = append(a.Path, a.Name)
		}
		for _, seg := range segments {
			a.Path = append(a.Path, seg)
		}
	}

	return a
}

func Int[T string | AKey](name T, options ...Option) *Attribute {
	return defAttr(name, TypeInt, options)
}

func Bool[T string | AKey](name T, options ...Option) *Attribute {
	return defAttr(name, TypeBool, options)
}

func Float[T string | AKey](name T, options ...Option) *Attribute {
	return defAttr(name, TypeFloat, options)
}

func String[T string | AKey](name T, options ...Option) *Attribute {
	return defAttr(name, TypeString, options)
}

func StringSlice[T string | AKey](name T, options ...Option) *Attribute {
	return defAttr(name, TypeStringSlice, options)
}

func Attributes(attrs ...*Attribute) []*Attribute {
	return attrs
}

// Root is the project document and the groups beside it. A scope among them
// (DefineScope) is given what it holds here: every resource kind the root declares,
// then itself.
func Root(attrs []*Attribute, children ...*Node) *Node {
	var resources []*Node
	for _, c := range children {
		if len(c.Children) == 0 {
			continue
		}
		if _, ok := ResourceOf(c.Children[0]); ok {
			resources = append(resources, c)
		}
	}
	for _, c := range children {
		if !IsScope(c) {
			continue
		}
		if iter := c.Children[0]; !slices.Contains(iter.Children, c) {
			iter.Children = append(append(iter.Children, resources...), c)
		}
	}
	return &Node{
		Group:      true,
		Attributes: attrs,
		Children:   children,
	}
}

// DefineScope declares a group whose instances hold resources of their own: every
// resource kind of the root, and the scope itself, so a scope nests as deep as the data
// writes it. The node graph is then cyclic: a walk led by the data ends where the data
// does, and a walk over the schema alone visits each node once.
func DefineScope(match string, attrs []*Attribute, opts ...NodeOption) *Node {
	return DefineGroup(match, DefineIterGroup(attrs).With(opts...)).With(GroupAnnotate(scopeKey, true))
}

const scopeKey = "scope"

// EveryResourceHolds declares, on the root, groups every resource kind of it holds in its
// own document beside the ones it declares, but those a kind Omits.
func EveryResourceHolds(groups ...*Node) NodeOption {
	return func(root *Node) {
		for _, iter := range Kinds(root.Children) {
			if _, ok := ResourceOf(iter); !ok {
				continue
			}
			omitted, _ := GroupAnnotation[[]string](iter, omitsKey)
			held := make([]*Node, 0, len(groups))
			for _, g := range groups {
				if key, _ := g.Match.(string); !slices.Contains(omitted, key) {
					held = append(held, g)
				}
			}
			Nested(held...)(iter)
		}
	}
}

// Omits is a kind declining the groups at these keys that the root's EveryResourceHolds
// gives every resource.
func Omits(keys ...string) NodeOption { return GroupAnnotate(omitsKey, keys) }

const omitsKey = "omits"

// EachNode calls fn with every node under root, root included, each once. A scope
// holds itself, so a walk over the schema alone goes through here rather than
// recursing by hand. fn returning false stops the walk.
func EachNode(root *Node, fn func(*Node) bool) {
	seen := map[*Node]bool{}
	var walk func(*Node) bool
	walk = func(n *Node) bool {
		if n == nil || seen[n] {
			return true
		}
		seen[n] = true
		if !fn(n) {
			return false
		}
		for _, c := range n.Children {
			if !walk(c) {
				return false
			}
		}
		return true
	}
	walk(root)
}

// EachGroup calls fn with every group reachable from groups and its iterator, each
// once, outer groups first. A scope holds itself, so a walk over the schema alone goes
// through here rather than recursing by hand. fn returning false stops the walk.
func EachGroup(groups []*Node, fn func(group, iter *Node) bool) {
	seen := map[*Node]bool{}
	var walk func([]*Node) bool
	walk = func(groups []*Node) bool {
		for _, g := range groups {
			if !g.Group || len(g.Children) == 0 || seen[g] {
				continue
			}
			seen[g] = true
			iter := g.Children[0]
			if !fn(g, iter) {
				return false
			}
			if iter.Group && !walk(iter.Children) {
				return false
			}
		}
		return true
	}
	walk(groups)
}

// IsScope reports whether a group was declared with DefineScope.
func IsScope(n *Node) bool {
	is, _ := n.Meta[scopeKey].(bool)
	return is
}

func Define(match StringMatch, attrs []*Attribute, children ...*Node) *Node {
	return &Node{
		Group:      false,
		Match:      match,
		Attributes: attrs,
		Children:   children,
	}
}

func DefineGroup(match string, children ...*Node) *Node {
	mustBeKey("group", match)
	return &Node{
		Group:    true,
		Match:    match,
		Children: children,
	}
}

func DefineIter(attrs []*Attribute, extra ...any) *Node {
	n := &Node{
		Group:      false,
		Match:      StringMatchAll{},
		Attributes: attrs,
	}
	for _, e := range extra {
		switch v := e.(type) {
		case *Node:
			n.Children = append(n.Children, v)
		case NodeOption:
			v(n)
		}
	}
	return n
}

// Nested attaches child groups authored inside a resource's own document — an
// map under a key of the resource's file, not a sibling directory.
// Passed to DefineIter alongside its attributes.
func Nested(children ...*Node) NodeOption {
	return func(n *Node) {
		n.Nested = true
		// Marking which children belong to the instance's own document lets the loader
		// and dumper route a resource that is also a container: nested data in its leaf
		// document, resource groups in directories below it.
		for _, child := range children {
			child.Nested = true
		}
		n.Children = append(n.Children, children...)
	}
}

// DefineBlock declares one object inside a resource's own document: its fields, and
// groups and lists of its own beneath it.
//
//	DefineBlock("build", []*Attribute{String(Key("dockerfile", "path"))},
//	    DefineList("steps", stepAttrs),
//	    DefineGroup("inputs", DefineIter(inputAttrs)),
//	)
//
//	build:
//	    dockerfile: {path: Dockerfile}
//	    steps:
//	        - name: site
//	    inputs:
//	        ui: {name: ui}
//
// A field alone needs no block: Key("build", "image") already nests it. A block is
// for a group or a list that belongs under a key rather than at the document root.
func DefineBlock(name string, attrs []*Attribute, children ...*Node) *Node {
	mustBeKey("block", name)
	return Define(name, attrs).With(Nested(children...))
}

// IsBlock reports a node that is one object under a fixed key, as DefineBlock makes:
// neither a group of named entries nor a list.
func IsBlock(n *Node) bool {
	if n == nil || n.Group || n.Sequence {
		return false
	}
	_, named := n.Match.(string)
	return named
}

// DefineList declares an ordered list of objects, a group authored as a YAML
// sequence:
//
//	DefineList("steps", []*Attribute{
//	    String("name", Required()), String("timeout"),
//	})
//
//	steps:
//	    - name: redact
//	    - name: tier-header
//	      timeout: 5s
//
// For a sequence, where order means something. A name-keyed group is the better
// default: a name is a handle, an index is not.
func DefineList(name string, attrs []*Attribute, extra ...any) *Node {
	mustBeKey("list", name)
	for _, a := range attrs {
		if term, ok := listUnsupported(a); ok {
			// Refusing at construction, loudly, beats compiling a list whose
			// elements quietly skip a projection. See the comment on the term list.
			panic(fmt.Sprintf("DefineList(%q): attribute %q declares %s, which does not run inside a list element", name, a.Name, term))
		}
	}
	return &Node{
		Group:    true,
		Sequence: true,
		Match:    name,
		Children: []*Node{DefineIter(attrs, extra...)},
	}
}

// listUnsupported names the terms whose work happens above the engine, in the
// per-instance passes a list element (one ordered value) never gets: a Duration
// would stay "50ms" and a Ref a name. Drawn from the Meta keys the interpreter
// dispatches on.
func listUnsupported(a *Attribute) (string, bool) {
	for _, term := range []string{"scalar", "ref"} {
		if _, ok := a.Meta[term]; !ok {
			continue
		}
		// A ByName reference needs no pass: the resolver skips it wherever it appears.
		if term == "ref" {
			if spec, ok := RefOf(a); ok && spec.ByName {
				continue
			}
		}
		return term + "()", true
	}
	return "", false
}

func DefineIterGroup(attrs []*Attribute, children ...*Node) *Node {
	return &Node{
		Group:      true,
		Match:      StringMatchAll{},
		Attributes: attrs,
		Children:   children,
	}
}

// Leaf names the document this group's instances keep their own fields in.
func Leaf(name string) NodeOption {
	mustBeKey("leaf", name)
	return func(n *Node) { n.Leaf = name }
}

// LeafOf is the document a group's instances keep their own fields in, as Leaf()
// declares, or "". Exported so a consumer mapping an address to a file does not
// re-derive the convention.
func LeafOf(n *Node) string {
	if n == nil {
		return ""
	}
	return n.Leaf
}

func (n *Node) With(opts ...NodeOption) *Node {
	for _, o := range opts {
		o(n)
	}
	return n
}

// Answers declares that a kind answers on a name of its own: one the platform
// generates for each resource of it. It lets a drawing put the internet in front
// of the right resources.
func Answers() NodeOption { return GroupAnnotate("answers", true) }

// AnswersOf reports whether a kind answers on a name.
func AnswersOf(n *Node) bool {
	a, _ := GroupAnnotation[bool](n, "answers")
	return a
}
