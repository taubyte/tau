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
	if a, element := matchIn(groupAttributes(root, group), field); a != nil {
		return a, element
	}
	if hit, ok := entryField(root, group, field); ok {
		return hit.Attribute, hit.element
	}
	return nil, false
}

// matchIn is the attribute of attrs that field addresses, or one element of.
func matchIn(attrs []*Attribute, field []string) (a *Attribute, element bool) {
	if a := matchAttr(attrs, field); a != nil {
		return a, false
	}
	if n := len(field); n > 0 && isIndex(field[n-1]) {
		if a := matchAttr(attrs, field[:n-1]); a != nil && a.Type == TypeStringSlice {
			return a, true
		}
	}
	return nil, false
}

func matchAttr(attrs []*Attribute, field []string) *Attribute {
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

// entryHit is a field of one entry of a group or one element of a list.
type entryHit struct {
	DocField
	element bool
	// entry is the entry's own path from the resource: the group's, then its key.
	entry []string
}

// entryField is the field of an entry that field addresses: the entries' path, a key
// (a position for a list), then the field's own path in the entry.
func entryField(root []*Node, group string, field []string) (entryHit, bool) {
	for f := range FieldsOf(KindOf(root, group), ownDocument{}) {
		if f.In == nil {
			continue
		}
		n, ok := entryDepth(f.In, field)
		if !ok || len(field)-n < len(f.At) || !slices.Equal(field[n:n+len(f.At)], f.At) {
			continue
		}
		if a, element := matchIn([]*Attribute{f.Attribute}, field[n+len(f.At):]); a != nil {
			return entryHit{DocField: f, element: element, entry: field[:n]}, true
		}
	}
	return entryHit{}, false
}

// entryDepth is how much of field addresses one entry of e: e's path, through each
// entry holding it, then its key.
func entryDepth(e *Entries, field []string) (int, bool) {
	start := 0
	if e.In != nil {
		var ok bool
		if start, ok = entryDepth(e.In, field); !ok {
			return 0, false
		}
	}
	at := append(slices.Clone(e.At), e.Name())
	end := start + len(at)
	if len(field) <= end || !slices.Equal(field[start:end], at) {
		return 0, false
	}
	if e.Group.Sequence && !isIndex(field[end]) {
		return 0, false
	}
	return end + 1, true
}

// KeyAt is the rule a group's entries are keyed by, when field addresses the group
// itself: what a new entry's key may be, and what it names. ok is false when field
// addresses no group; the rule is nil for a group that keys its entries by anything.
func KeyAt(root []*Node, group string, field []string) (key *Attribute, ok bool) {
	for f := range FieldsOf(KindOf(root, group), ownDocument{}) {
		for e := f.In; e != nil; e = e.In {
			start := 0
			if e.In != nil {
				var ok bool
				if start, ok = entryDepth(e.In, field); !ok {
					continue
				}
			}
			if slices.Equal(field[start:], append(slices.Clone(e.At), e.Name())) {
				return e.Group.Children[0].Key, true
			}
		}
	}
	return nil, false
}

// RefAt is what the value at field refers to: its own reference, or, for the attribute
// an entry's key rule takes its name from, the key's.
func RefAt(root []*Node, group string, field []string) (RefSpec, bool) {
	a, _ := matchField(root, group, field)
	if a == nil {
		return RefSpec{}, false
	}
	if spec, ok := RefOf(a); ok {
		return spec, true
	}
	hit, ok := entryField(root, group, field)
	if !ok || hit.Attribute != a {
		return RefSpec{}, false
	}
	key := hit.In.Group.Children[0].Key
	if key == nil {
		return RefSpec{}, false
	}
	spec, ok := RefOf(key)
	if !ok || spec.NameFrom != a.Name || len(hit.At) > 0 {
		return RefSpec{}, false
	}
	return spec, true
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
// A field of an entry reads it beside itself in that entry.
func ReferredKind(root []*Node, group string, spec RefSpec, field []string) (kind string, at []string) {
	k, entry := GroupAttribute(root, group, spec.KindFrom), []string(nil)
	if own, _ := matchIn(groupAttributes(root, group), field); own == nil {
		if hit, ok := entryField(root, group, field); ok {
			k, entry = attrByName(hit.Holder.Attributes, spec.KindFrom), hit.entry
		}
	}
	if k == nil {
		return "", nil
	}
	field = field[len(entry):]
	if n := len(k.Path); k.Captures && n > 0 && n <= len(field) {
		return field[n-1], nil
	}
	if p := AuthoredPath(k); p != nil {
		return "", append(slices.Clone(entry), p...)
	}
	return "", nil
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
