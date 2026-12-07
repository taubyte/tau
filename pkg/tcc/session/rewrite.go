package session

import (
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/engine"
)

// place is where a resource is: its kind, the scope it sits in, and its name.
type place struct {
	kind, scope, name string
}

// renaming is what a move changes: one resource's place, and, when it is a scope,
// the scope of everything inside it.
type renaming struct {
	from, to   place
	fromAt, at []string
	scope      bool
}

// placeOf is where the resource at res is: a scope's own address included, which names
// no kind below it.
func (s *Session) placeOf(res []string) (place, error) {
	if c, ok := s.container(); ok && len(res) >= 2 && res[len(res)-2] == c.Group {
		return place{kind: c.Group, scope: s.ownScope(res[:len(res)-2]), name: res[len(res)-1]}, nil
	}
	kind, name, scope, err := s.resourceAt(res)
	return place{kind: kind, scope: scope, name: name}, err
}

func (r renaming) inner(p place) string { return path.Join(p.scope, p.name) }

// target is where what p named is after the move.
func (r renaming) target(p place) place {
	if p == r.from {
		return r.to
	}
	if r.scope {
		p.scope = r.within(p.scope)
	}
	return p
}

// within is a scope path after the move: the moved scope's own, or one below it, takes
// its new path.
func (r renaming) within(scope string) string {
	was := r.inner(r.from)
	if scope != was && !strings.HasPrefix(scope, was+"/") {
		return scope
	}
	return r.inner(r.to) + strings.TrimPrefix(scope, was)
}

// address is where the resource at res is after the move.
func (r renaming) address(res []string) []string {
	if len(res) < len(r.fromAt) || !slices.Equal(res[:len(r.fromAt)], r.fromAt) {
		return res
	}
	return append(slices.Clone(r.at), res[len(r.fromAt):]...)
}

// edit is one value a move rewrites, at the address the resource has after it.
type edit struct {
	res, field []string
	value      any
}

// referrer is one resource's document being read for references: where its references
// are looked up before the move and after it.
type referrer struct {
	res        []string
	group      string
	own, moved string
}

// rewrites is every reference the move would break, written again so it reaches the same
// resource from where the referrer is after the move: one naming what moves or something
// in a scope that moves, and a relative one written by something that moves.
func (s *Session) rewrites(r renaming) ([]edit, error) {
	var edits []edit
	err := fsys.Walk(s.fs, "/", func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		res, ok := s.ResourceAt(p)
		if !ok {
			return nil
		}
		doc, err := s.Get(res, nil)
		if err != nil {
			return nil
		}
		at := r.address(res)
		ref := referrer{res: res, group: s.resGroup(res), own: s.ownScope(res), moved: s.ownScope(at)}
		var found []edit
		s.references(r, ref, nil, doc, &found)
		for _, e := range found {
			edits = append(edits, edit{res: at, field: e.field, value: e.value})
		}
		return nil
	})
	return edits, err
}

// references walks one value of a referrer's document for references the move changes.
func (s *Session) references(r renaming, ref referrer, at []string, v any, out *[]edit) {
	var fv FieldValues
	known := false
	if len(at) > 0 && s.bind.Completer != nil {
		fv, known = s.bind.Completer.Field(ref.group, at)
	}
	kind := ""
	if known && fv.Ref != nil {
		if k, ok := s.refKind(ref.res, *fv.Ref); ok {
			kind = k.Group
		}
	}
	switch held := v.(type) {
	case string:
		if kind != "" && !fv.Key {
			if written, changed := r.rewritten(kind, ref, held); changed {
				*out = append(*out, edit{field: slices.Clone(at), value: written})
			}
		}
	case []any:
		if kind != "" && !fv.Key {
			s.list(r, ref, kind, at, held, out)
			return
		}
		for i, el := range held {
			s.references(r, ref, append(slices.Clip(at), strconv.Itoa(i)), el, out)
		}
	case map[string]any:
		if kind != "" && fv.Key && fv.Ref.NameFrom != "" {
			s.labels(r, ref, kind, fv.Ref.NameFrom, at, held, out)
		}
		for k, sub := range held {
			s.references(r, ref, append(slices.Clip(at), k), sub, out)
		}
	}
}

// list rewrites a list of references whole, when any of them changes.
func (s *Session) list(r renaming, ref referrer, kind string, at []string, held []any, out *[]edit) {
	next := make([]any, len(held))
	changed := false
	for i, el := range held {
		next[i] = el
		if name, ok := el.(string); ok {
			if written, ok := r.rewritten(kind, ref, name); ok {
				next[i], changed = written, true
			}
		}
	}
	if changed {
		*out = append(*out, edit{field: slices.Clone(at), value: next})
	}
}

// labels is the entries of a group filed under their target's name: an entry with no name
// of its own whose label no longer reaches its target is given one that does. The label
// is the author's handle, so it stays.
func (s *Session) labels(r renaming, ref referrer, kind, nameFrom string, at []string, held map[string]any, out *[]edit) {
	for label, entry := range held {
		fields, _ := entry.(map[string]any)
		if _, named := fields[nameFrom]; named {
			continue
		}
		if written, changed := r.rewritten(kind, ref, label); changed {
			*out = append(*out, edit{field: append(slices.Clone(at), label, nameFrom), value: written})
		}
	}
}

// rewritten is written again so it reaches, from where the referrer is after the move,
// what it reached before: absolute when it was, or when the target is no longer below.
func (r renaming) rewritten(kind string, ref referrer, written string) (string, bool) {
	scope, name := engine.RefPath(ref.own, written)
	was := place{kind: kind, scope: scope, name: name}
	now := r.target(was)
	if now == was && ref.own == ref.moved {
		return "", false
	}
	next := spelled(ref.moved, now, strings.HasPrefix(written, "/"))
	return next, next != written
}

// spelled is how a resource at p is named from own: by name in its own scope, by the
// path below it when it is below, and from the project root otherwise, since a path
// never walks outward.
func spelled(own string, p place, absolute bool) string {
	if !absolute {
		switch {
		case p.scope == own:
			return p.name
		case own == "":
			return p.scope + "/" + p.name
		case strings.HasPrefix(p.scope, own+"/"):
			return strings.TrimPrefix(p.scope, own+"/") + "/" + p.name
		}
	}
	return "/" + path.Join(p.scope, p.name)
}
