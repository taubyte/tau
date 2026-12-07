package engine

import "slices"

// findAttr locates the attribute of a resource group addressed by field (see
// matchField); nil for an unknown path.
func findAttr(root []*Node, group string, field []string) *Attribute {
	a, _ := matchField(root, group, field)
	return a
}

// matchField locates the attribute addressed by field. It matches an attribute's
// canonical Path, and also a single element of a list field addressed by a trailing numeric index —
// e.g. ["block","items","0"] resolves to the "block/items" StringSlice, so
// per-element validation/completion of a list works the same as the whole field.
// element reports that latter case (the value is one scalar item, not the list).
// Returns (nil, false) for an unknown path.
func matchField(root []*Node, group string, field []string) (a *Attribute, element bool) {
	if a := matchAttr(root, group, field); a != nil {
		return a, false
	}
	if n := len(field); n > 0 && isIndex(field[n-1]) {
		if a := matchAttr(root, group, field[:n-1]); a != nil && a.Type == TypeStringSlice {
			return a, true
		}
	}
	return nil, false
}

func matchAttr(root []*Node, group string, field []string) *Attribute {
	attrs := groupAttributes(root, group)
	for _, a := range attrs {
		if fieldPathEq(fieldPath(a), field) {
			return a
		}
	}
	// A field under a switch (`to: {<branch>: {name: …}}`) is addressed by the key
	// the document wrote. The switch's own attribute is that key rather than a value under
	// it, so it is not a field there.
	for _, a := range attrs {
		if !a.Captures && pathAdmits(a.Path, field) {
			return a
		}
	}
	return nil
}

func groupAttributes(root []*Node, group string) []*Attribute {
	if iter := KindOf(root, group); iter != nil {
		return iter.Attributes
	}
	return nil
}

// pathAdmits reports whether an authored path is one of the locations path names: a plain
// segment by equality, a finite one by membership.
func pathAdmits(path []StringMatch, field []string) bool {
	if len(path) == 0 || len(path) != len(field) {
		return false
	}
	for i, seg := range path {
		switch m := seg.(type) {
		case string:
			if m != field[i] {
				return false
			}
		case FiniteMatcher:
			if !slices.Contains(m.Values(), field[i]) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// FieldAt is the attribute an authored field path addresses in group, and whether the
// path names one element of a list field rather than the list; nil for an unknown path.
func FieldAt(root []*Node, group string, field []string) (*Attribute, bool) {
	return matchField(root, group, field)
}

// AuthoredPath is where an attribute is written, nil when that is not one plain path.
func AuthoredPath(a *Attribute) []string { return fieldPath(a) }

// GroupAttribute is group's attribute called name, nil when it has none.
func GroupAttribute(root []*Node, group, name string) *Attribute {
	return attrByName(groupAttributes(root, group), name)
}

// ReferredKind is where a reference whose RefSpec says KindFrom learns the kind it names,
// for the value at field: the key the document wrote, when the kind is a switch's
// (`forward: {function: …}`), or else the authored path to read it at. Both are empty
// when group declares no such attribute.
func ReferredKind(root []*Node, group string, spec RefSpec, field []string) (kind string, at []string) {
	k := GroupAttribute(root, group, spec.KindFrom)
	if k == nil {
		return "", nil
	}
	if n := len(k.Path); k.Captures && n > 0 && n <= len(field) {
		return field[n-1], nil
	}
	return "", AuthoredPath(k)
}

func isIndex(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
