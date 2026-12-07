package engine

import "iter"

// Kinds yields every group of root that has an iterator, by its key ("" for a group
// with none), with that iterator: the node a kind's attributes, children and
// annotations sit on.
func Kinds(root []*Node) iter.Seq2[string, *Node] {
	return func(yield func(string, *Node) bool) {
		for _, g := range root {
			if len(g.Children) == 0 {
				continue
			}
			key, _ := g.Match.(string)
			if !yield(key, g.Children[0]) {
				return
			}
		}
	}
}

// KindOf is the iterator of root's group at key, nil when root has none.
func KindOf(root []*Node, key string) *Node {
	for k, iter := range Kinds(root) {
		if k == key {
			return iter
		}
	}
	return nil
}

// GroupAnnotation is the value GroupAnnotate set on n at key, and whether n carries
// one of type T. A nil node carries none.
func GroupAnnotation[T any](n *Node, key string) (T, bool) {
	if n == nil {
		var zero T
		return zero, false
	}
	v, ok := n.Meta[key].(T)
	return v, ok
}

// Annotation is the value Annotate set on a at key, and whether a carries one of
// type T. A nil attribute carries none.
func Annotation[T any](a *Attribute, key string) (T, bool) {
	if a == nil {
		var zero T
		return zero, false
	}
	v, ok := a.Meta[key].(T)
	return v, ok
}

// ResourceOf is what Resource() declared on a kind's iterator, and whether it did.
func ResourceOf(n *Node) ([4]string, bool) { return GroupAnnotation[[4]string](n, "resource") }

// SingularOf is the Go name Singular() declared on a node, or "".
func SingularOf(n *Node) string {
	s, _ := GroupAnnotation[string](n, "singular")
	return s
}

// RefOf is the reference an attribute declares, and whether it declares one.
func RefOf(a *Attribute) (RefSpec, bool) { return Annotation[RefSpec](a, "ref") }

// EnumOf is the closed set of values an attribute may hold, and whether it has one.
func EnumOf(a *Attribute) ([]string, bool) { return Annotation[[]string](a, "enum") }

// ScalarOf is the scalar codec an attribute is parsed and formatted with, and
// whether it has one.
func ScalarOf(a *Attribute) (ScalarSpec, bool) { return Annotation[ScalarSpec](a, "scalar") }
