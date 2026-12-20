package interp

import (
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

// A restriction is the compiled object cut down to a subset of its instances. The
// caller says which ids are kept; this does the structural half: a resource not kept is
// dropped, and an emptied group with it; a scope stays while anything in it does; ids
// are never rewritten; the index and records lose entries naming anything dropped. The
// original is untouched.

// Restrict returns flat holding exactly the resources `keep` answers true for, plus the
// scopes they sit in. root is the shape the object was compiled to — the lowered one,
// for a vocabulary that lowers. A restriction must be closed under references: one
// that keeps a resource and drops what it references is refused, ErrIncoherent.
func Restrict(root *engine.Node, flat map[string]any, keep func(id string) bool) (map[string]any, error) {
	out := restrict(root, flat, keep)
	if err := incoherentRestriction(root, flat, out); err != nil {
		return nil, err
	}
	return out, nil
}

func restrict(root *engine.Node, flat map[string]any, keep func(id string) bool) map[string]any {
	r := newRestriction(root)
	r.keep = keep

	// A bare tree, from a schema that neither indexes nor lowers, is the object itself.
	if !enveloped(flat) {
		out, _ := r.scope(flat)
		return out
	}
	out := make(map[string]any, len(flat))
	for key, val := range flat {
		out[key] = val
	}
	if object, ok := flat[ObjectKey].(map[string]any); ok {
		out[ObjectKey], _ = r.scope(object)
	}
	if indexes, ok := flat[IndexesKey].(map[string]any); ok {
		out[IndexesKey] = r.indexes(indexes)
	}
	if rec, ok := flat[LoweredKey].(map[string]any); ok {
		out[LoweredKey] = r.lowered(rec)
	}
	if rec, ok := flat[ResolvedKey].(map[string]any); ok {
		out[ResolvedKey] = r.resolved(rec)
	}
	if rec, ok := flat[MountedKey].(map[string]any); ok {
		kept := map[string]any{}
		for id, v := range rec {
			if !r.dropped[id] {
				kept[id] = v
			}
		}
		out[MountedKey] = kept
	}
	return out
}

// enveloped is whether flat is the object under ObjectKey with its records beside it.
func enveloped(flat map[string]any) bool {
	for _, key := range []string{ObjectKey, IndexesKey, LoweredKey, ResolvedKey, MountedKey} {
		if _, ok := flat[key]; ok {
			return true
		}
	}
	return false
}

// newRestriction reads which groups hold resources and which are scopes. A group
// declaring no resource is configuration and travels whole with what holds it.
func newRestriction(root *engine.Node) restriction {
	r := restriction{root: root, groups: map[string]bool{}, containers: map[string]bool{}, dropped: map[string]bool{}}
	for _, key := range ContainerKeys(root) {
		r.containers[key] = true
	}
	for _, g := range root.Children {
		key, _ := g.Match.(string)
		if key == "" || len(g.Children) == 0 {
			continue
		}
		if _, ok := engine.ResourceOf(g.Children[0]); ok || r.containers[key] {
			r.groups[key] = true
		}
	}
	return r
}

type restriction struct {
	root               *engine.Node
	groups, containers map[string]bool
	keep               func(string) bool
	// dropped is every id the walk removed, which is what the index and the records are
	// cleaned of: a segment naming one is an entry pointing at nothing.
	dropped map[string]bool
}

// scope copies one level of the object, keeping what is kept, and reports whether
// anything under it was.
func (r restriction) scope(level map[string]any) (map[string]any, bool) {
	out := make(map[string]any, len(level))
	found := false
	for key, val := range level {
		instances, ok := val.(map[string]any)
		if !r.groups[key] || !ok {
			out[key] = val
			continue
		}
		kept := make(map[string]any, len(instances))
		for id, v := range instances {
			res, ok := v.(map[string]any)
			// NOT A RESOURCE: an entry this level declares for itself, keyed by the label
			// of what it reaches. It belongs to whatever holds it and goes where that goes.
			if !ok || !HeldResource(r.root, key, id) {
				kept[id] = v
				continue
			}
			if r.containers[key] {
				inner, inside := r.scope(res)
				if r.keep(id) || inside {
					kept[id] = inner
					found = true
					continue
				}
				r.drop(id, res)
				continue
			}
			if r.keep(id) {
				kept[id] = res
				found = true
				continue
			}
			r.dropped[id] = true
		}
		if len(kept) > 0 {
			out[key] = kept
		}
	}
	return out, found
}

// drop records a whole subtree as gone: a scope nothing is kept in takes everything in
// it, and every id inside is one the index may name.
func (r restriction) drop(id string, res map[string]any) {
	r.dropped[id] = true
	for key, val := range res {
		instances, ok := val.(map[string]any)
		if !r.groups[key] || !ok {
			continue
		}
		for inner, v := range instances {
			m, ok := v.(map[string]any)
			if !ok || !HeldResource(r.root, key, inner) {
				continue
			}
			if r.containers[key] {
				r.drop(inner, m)
				continue
			}
			r.dropped[inner] = true
		}
	}
}

// names reports whether a path written as segments names something dropped.
func (r restriction) names(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		if r.dropped[seg] {
			return true
		}
	}
	return false
}

// indexes keeps every entry that names nothing dropped. A key whose values were all
// dropped goes too — it held something, and now holds nothing a reader could follow.
// A key that held nothing to begin with is a reservation, and stays.
func (r restriction) indexes(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for key, val := range in {
		if r.names(key) {
			continue
		}
		switch vals := val.(type) {
		case []string:
			kept := make([]string, 0, len(vals))
			for _, v := range vals {
				if !r.names(v) {
					kept = append(kept, v)
				}
			}
			if len(kept) == 0 && len(vals) > 0 {
				continue
			}
			out[key] = kept
		case []any:
			kept := make([]any, 0, len(vals))
			for _, v := range vals {
				if s, ok := v.(string); ok && r.names(s) {
					continue
				}
				kept = append(kept, v)
			}
			if len(kept) == 0 && len(vals) > 0 {
				continue
			}
			out[key] = kept
		case string:
			if !r.names(vals) {
				out[key] = vals
			}
		default:
			out[key] = val
		}
	}
	return out
}

// lowered keeps the provenance of what is kept and the entries written onto it.
func (r restriction) lowered(rec map[string]any) map[string]any {
	out := make(map[string]any, len(rec))
	for key, val := range rec {
		out[key] = val
	}
	if resources, ok := rec["resources"].(map[string]any); ok {
		kept := map[string]any{}
		for id, v := range resources {
			if !r.dropped[id] {
				kept[id] = v
			}
		}
		out["resources"] = kept
	}
	// THE RECORD IS A LIST OF MAPS, typed one way fresh from a compile and another
	// after a wire format; both are the same entries.
	switch entries := rec["entries"].(type) {
	case []any:
		kept := make([]any, 0, len(entries))
		for _, v := range entries {
			m, _ := v.(map[string]any)
			if on, _ := m["on"].(string); r.dropped[on] {
				continue
			}
			kept = append(kept, v)
		}
		out["entries"] = kept
	case []map[string]any:
		kept := make([]map[string]any, 0, len(entries))
		for _, m := range entries {
			if on, _ := m["on"].(string); r.dropped[on] {
				continue
			}
			kept = append(kept, m)
		}
		out["entries"] = kept
	}
	return out
}
