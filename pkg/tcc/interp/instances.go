package interp

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

// Instance is one resource or scope of a compiled object, and where it sits.
type Instance struct {
	ID   string
	Kind string
	Name string
	// Scope is the path of scope names holding it, "" at the root.
	Scope string
	// Fields is the compiled instance itself.
	Fields map[string]any
	// Resource says its kind is a resource; Container that it is a scope. A
	// lowered resource is both.
	Resource  bool
	Container bool
}

// Instances is every resource and scope of a compiled object, sorted by scope, kind
// and name. flat is the compiled object or the tree under its ObjectKey, and root the
// shape it was compiled to. An entry a resource declares for itself, under a key that
// also holds resources, is neither.
func Instances(root *engine.Node, flat map[string]any) []Instance {
	if inner, ok := flat[ObjectKey].(map[string]any); ok {
		flat = inner
	}
	w := newInstanceWalk(root)
	w.walk(flat, "", "", nil)
	slices.SortFunc(w.out, func(a, b Instance) int {
		return cmp.Or(cmp.Compare(a.Scope, b.Scope), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return w.out
}

func newInstanceWalk(root *engine.Node) *instanceWalk {
	w := &instanceWalk{kinds: map[string]*engine.Node{}, containers: map[string]bool{}}
	w.idField, w.nameField = engine.IdentityOf(root)
	if root != nil {
		for key, iter := range engine.Kinds(root.Children) {
			w.kinds[key] = iter
		}
		for _, key := range ContainerKeys(root) {
			w.containers[key] = true
		}
	}
	return w
}

type instanceWalk struct {
	kinds              map[string]*engine.Node
	containers         map[string]bool
	idField, nameField string
	out                []Instance
	// seen, non-nil, is the walk recording for the kernel: where each identity was
	// first met. What it then records in skipped is every entry of a resource or scope
	// group it left out, and every identity met twice, which the kernel reports as
	// RuleIdentity. Instances records nothing, so pays for none of it.
	seen    map[string]string
	skipped []Violation
	// twice is where each identity met more than once was met after the first, made
	// only when one is.
	twice map[string][]string
}

// heldTwice records each identity met more than once at every place after the first
// in path order, so the report is the same whichever the walk met first.
func (w *instanceWalk) heldTwice() {
	for id, more := range w.twice {
		all := append(more, w.seen[id])
		slices.Sort(all)
		for _, at := range all[1:] {
			w.skip(at, "%s is also %s", id, all[0])
		}
	}
}

// recording is a walk for the kernel.
func (w *instanceWalk) recording() *instanceWalk {
	w.seen = map[string]string{}
	return w
}

// walk visits one scope: at is its path of scope names, where its path of keys, and
// holder the instance holding it, nil at the root. An entry the holder declares for
// itself, under a key that also holds resources, is not one of them.
func (w *instanceWalk) walk(scope map[string]any, at, where string, holder *engine.Node) {
	recording := w.seen != nil
	for group, val := range scope {
		iter, known := w.kinds[group]
		instances, ok := val.(map[string]any)
		if !known || !ok {
			continue
		}
		_, resource := engine.ResourceOf(iter)
		container := w.containers[group]
		if !resource && !container {
			continue
		}
		for id, v := range instances {
			var here string
			if recording {
				here = joinScope(where, group+"/"+id)
			}
			fields, ok := v.(map[string]any)
			if !ok || !keyedByIdentity(iter, w.idField, id) {
				if recording && !ownedBy(holder, group) {
					w.skip(here, "is filed under %q, which is not an %s", id, w.idField)
				}
				continue
			}
			name, _ := fields[w.nameField].(string)
			if name == "" {
				if recording {
					w.skip(here, "has no %s", w.nameField)
				}
				continue
			}
			if recording {
				if _, twice := w.seen[id]; twice {
					if w.twice == nil {
						w.twice = map[string][]string{}
					}
					w.twice[id] = append(w.twice[id], here)
				} else {
					w.seen[id] = here
				}
			}
			w.out = append(w.out, Instance{ID: id, Kind: group, Name: name, Scope: at, Fields: fields, Resource: resource, Container: container})
			if container {
				w.walk(fields, joinScope(at, name), here, iter)
			}
		}
	}
}

// ownedBy is whether holder declares group for itself, so its entries are its own and
// not resources.
func ownedBy(holder *engine.Node, group string) bool {
	for _, g := range ownGroups(holder) {
		if key, _ := g.Match.(string); key == group {
			return true
		}
	}
	return false
}

func (w *instanceWalk) skip(at, format string, args ...any) {
	w.skipped = append(w.skipped, Violation{Rule: RuleIdentity, At: at, Detail: fmt.Sprintf(format, args...)})
}

func joinScope(at, name string) string {
	if at == "" {
		return name
	}
	return at + "/" + name
}
