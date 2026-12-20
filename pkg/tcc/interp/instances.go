package interp

import (
	"cmp"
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
	w := instanceWalk{kinds: map[string]*engine.Node{}, containers: map[string]bool{}}
	w.idField, w.nameField = engine.IdentityOf(root)
	if root != nil {
		for key, iter := range engine.Kinds(root.Children) {
			w.kinds[key] = iter
		}
		for _, key := range ContainerKeys(root) {
			w.containers[key] = true
		}
	}
	w.walk(flat, "")
	slices.SortFunc(w.out, func(a, b Instance) int {
		return cmp.Or(cmp.Compare(a.Scope, b.Scope), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return w.out
}

type instanceWalk struct {
	kinds              map[string]*engine.Node
	containers         map[string]bool
	idField, nameField string
	out                []Instance
}

func (w *instanceWalk) walk(scope map[string]any, at string) {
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
			fields, ok := v.(map[string]any)
			if !ok || !keyedByIdentity(iter, w.idField, id) {
				continue
			}
			name, _ := fields[w.nameField].(string)
			if name == "" {
				continue
			}
			w.out = append(w.out, Instance{ID: id, Kind: group, Name: name, Scope: at, Fields: fields, Resource: resource, Container: container})
			if container {
				w.walk(fields, joinScope(at, name))
			}
		}
	}
}

func joinScope(at, name string) string {
	if at == "" {
		return name
	}
	return at + "/" + name
}
