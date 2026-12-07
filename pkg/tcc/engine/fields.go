package engine

import (
	"iter"
	"strings"
)

// DocField is one attribute of a node's document, where FieldsOf met it.
type DocField struct {
	Attribute *Attribute
	// Holder is the node the attribute is declared on: the node walked, a block, or
	// the entry iterator of In.
	Holder *Node
	// At is the blocks between the attribute and what holds it: the node walked, or
	// an entry of In.
	At []string
	// In is the group or list whose every entry has this field; nil for a field of
	// the node walked.
	In *Entries
}

// Path is the attribute's key from what holds it: its blocks, then its name.
func (f DocField) Path() string { return joinKeys(f.At, f.Attribute.Name) }

// Entries is a group of named entries or a list of ordered ones inside a node's
// document.
type Entries struct {
	Group *Node
	// Holder is the node the group is declared under: the node walked, a block, or
	// the entry iterator of In.
	Holder *Node
	// At is the blocks between the group and what holds it.
	At []string
	// In is the group or list whose every entry holds this one; nil when the node
	// walked holds it.
	In *Entries
}

// Name is the key the entries are written under.
func (e *Entries) Name() string {
	name, _ := e.Group.Match.(string)
	return name
}

// Path is where the entries sit from what holds them: their blocks, then their key.
func (e *Entries) Path() string { return joinKeys(e.At, e.Name()) }

// Holds tells a field walk which children of a node the node holds rather than
// has: their attributes are no fields of its document.
type Holds interface {
	Holds(child *Node) bool
}

// FieldsOf yields every attribute of n's document. A block's attributes are its
// holder's, one key down; a group's or a list's are each entry's, and an entry has
// blocks and groups of its own. Any other child is looked through. A child holds
// says n holds is left out, and so is one already on the way down, since a scope
// holds itself. holds may be nil.
func FieldsOf(n *Node, holds Holds) iter.Seq[DocField] {
	return func(yield func(DocField) bool) {
		w := fieldWalk{holds: holds, yield: yield, on: map[*Node]bool{}}
		w.walk(n, nil, nil)
	}
}

type fieldWalk struct {
	holds Holds
	yield func(DocField) bool
	on    map[*Node]bool
}

func (w *fieldWalk) walk(n *Node, at []string, in *Entries) bool {
	if n == nil || w.on[n] {
		return true
	}
	w.on[n] = true
	defer delete(w.on, n)
	for _, a := range n.Attributes {
		if a != nil && !w.yield(DocField{Attribute: a, Holder: n, At: at, In: in}) {
			return false
		}
	}
	for _, c := range n.Children {
		if w.holds != nil && w.holds.Holds(c) {
			continue
		}
		key, _ := c.Match.(string)
		var ok bool
		switch {
		case IsBlock(c):
			ok = w.walk(c, append(at[:len(at):len(at)], key), in)
		case c.Group && key != "" && len(c.Children) > 0:
			ok = w.walk(c.Children[0], nil, &Entries{Group: c, Holder: n, At: at, In: in})
		default:
			ok = w.walk(c, at, in)
		}
		if !ok {
			return false
		}
	}
	return true
}

func joinKeys(at []string, last string) string {
	if len(at) == 0 {
		return last
	}
	return strings.Join(at, "/") + "/" + last
}
