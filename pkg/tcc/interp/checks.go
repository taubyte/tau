package interp

import (
	"slices"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

// Check holds what it is declared on to something only the whole compiled object
// answers: a second resource, a reference the compile resolved, what a lowering
// produced. Declared on a kind it is handed that kind's instances, and on the root
// every resource. C is what the vocabulary gives every check, F what one finds.
type Check[C, F any] interface {
	Check(c C, held []Instance) []F
}

const checksKey = "checks"

// Checks declares checks on a kind, held to its instances, or on the root, held to
// every resource, after any declared there before.
func Checks[C, F any](checks ...Check[C, F]) engine.NodeOption {
	return func(n *engine.Node) {
		had, _ := engine.GroupAnnotation[[]Check[C, F]](n, checksKey)
		engine.GroupAnnotate(checksKey, append(slices.Clone(had), checks...))(n)
	}
}

// RunChecks runs every check root declares over a compiled object: each kind's against
// its instances, in the order the root declares its groups, then the root's against
// every resource, each in the order declared.
func RunChecks[C, F any](root *engine.Node, checked *Checked, c C) []F {
	var out []F
	for kind, iter := range engine.Kinds(root.Children) {
		declared, _ := engine.GroupAnnotation[[]Check[C, F]](iter, checksKey)
		for _, check := range declared {
			out = append(out, check.Check(c, checked.Of(kind))...)
		}
	}
	declared, _ := engine.GroupAnnotation[[]Check[C, F]](root, checksKey)
	for _, check := range declared {
		out = append(out, check.Check(c, checked.Resources())...)
	}
	return out
}

// Checked is a compiled object as a check reads it: its resources and scopes, the
// references its compile resolved and what it lowered.
type Checked struct {
	// Object is the compiled object as handed over.
	Object    map[string]any
	Instances []Instance
	Edges     []Edge
	Lowered   Lowered

	byID   map[string]Instance
	byKind map[string][]Instance
	byName map[instanceName]Instance
}

type instanceName struct{ kind, scope, name string }

// NewChecked reads a compiled object, root being the shape it was compiled to.
func NewChecked(root *engine.Node, flat map[string]any) *Checked {
	c := &Checked{
		Object:    flat,
		Instances: Instances(root, flat),
		Edges:     ResolvedOf(flat).Edges,
		Lowered:   LoweredOf(flat),
		byID:      map[string]Instance{},
		byKind:    map[string][]Instance{},
		byName:    map[instanceName]Instance{},
	}
	for _, in := range c.Instances {
		c.byID[in.ID] = in
		c.byKind[in.Kind] = append(c.byKind[in.Kind], in)
		c.byName[instanceName{in.Kind, in.Scope, in.Name}] = in
	}
	return c
}

// Of is every instance of a kind.
func (c *Checked) Of(kind string) []Instance { return c.byKind[kind] }

// Resources is every instance whose kind is a resource.
func (c *Checked) Resources() []Instance {
	out := make([]Instance, 0, len(c.Instances))
	for _, in := range c.Instances {
		if in.Resource {
			out = append(out, in)
		}
	}
	return out
}

// ByID is the instance filed under id.
func (c *Checked) ByID(id string) (Instance, bool) {
	in, ok := c.byID[id]
	return in, ok
}

// Find is the instance of a kind that a path written in scope own names, read the way
// the compile reads a reference.
func (c *Checked) Find(kind, own, path string) (Instance, bool) {
	scope, name := engine.RefPath(own, path)
	in, ok := c.byName[instanceName{kind, scope, name}]
	return in, ok
}
