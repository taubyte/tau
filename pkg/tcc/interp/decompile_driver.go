package interp

import (
	"fmt"
	"path"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp/utils"
	"github.com/taubyte/tau/pkg/tcc/object"
	"github.com/taubyte/tau/pkg/tcc/transform"
)

// decompileOrder is the groups to run the per-resource inverse over: every top-level
// group that declares a resource descriptor, in the order the vocabulary declares them.
//
// Order does not affect the result — every nested walk runs before any rename, and
// each inverse touches only its own group and disjoint keys.
func decompileOrder(root *engine.Node) []string {
	var out []string
	for _, g := range root.Children {
		key, _ := g.Match.(string)
		if key == "" || len(g.Children) == 0 {
			continue
		}
		if _, ok := engine.ResourceOf(g.Children[0]); !ok {
			continue // the scope container
		}
		out = append(out, key)
	}
	return out
}

// NewDecompileDriver is the inverse of CompileDriver and the reference pass, driven by
// the same DSL tree: it rewrites the flat compiled keys back to their authored
// shape. The chroot unwrap and engine.Dump stay separate.
func NewDecompileDriver(root *engine.Node) transform.Transformer[object.Refrence] {
	return &decompileDriver{root: root}
}

type decompileDriver struct {
	root *engine.Node
}

func (d *decompileDriver) Process(ct transform.Context[object.Refrence], o object.Object[object.Refrence]) (object.Object[object.Refrence], error) {
	// WHAT THE COMPILE WAS GIVEN is never written back: the repository does not hold it.
	for _, a := range d.root.Attributes {
		if engine.GivenAs(a) != "" {
			o.Delete(a.Name)
		}
		if sc, ok := engine.ScalarOf(a); ok {
			holder, field, err := rootHolderOf(o, a)
			if err != nil {
				return nil, err
			}
			if holder != nil {
				if err := sc.Format(holder, field); err != nil {
					return nil, err
				}
			}
		}
	}
	// Refs are inverted first, over the whole object, before any id->name key swap
	// renames their target groups; then the per-resource inverse, containers first.
	containers := ContainerKeys(d.root)
	idField, nameField := engine.IdentityOf(d.root)
	resourceContainers := map[string]bool{}
	for _, key := range containers {
		if group := findGroup(d.root, key); group != nil && len(group.Children) > 0 {
			_, resourceContainers[key] = engine.ResourceOf(group.Children[0])
		}
	}
	pipe := []transform.Transformer[object.Refrence]{
		utils.Global(containers, &decompileRefs{groups: d.root.Children, containers: containers, idField: idField, nameField: nameField}),
		&decompileApps{containers: containers, resources: resourceContainers, idField: idField, nameField: nameField},
	}
	// Every nested walk runs before any instance is renamed: a held resource is told
	// from a declared entry by its id key, which its own group's rename takes away.
	for _, nestedOnly := range []bool{true, false} {
		for _, key := range decompileOrder(d.root) {
			g := findGroup(d.root, key)
			if g == nil || len(g.Children) == 0 {
				continue
			}
			pipe = append(pipe, utils.Global(containers, &decompileResource{
				groupKey: key, iter: g.Children[0], groups: d.root.Children,
				idField: idField, nameField: nameField, nestedOnly: nestedOnly,
			}))
		}
	}
	return transform.Pipe(ct, o, pipe...)
}

// decompileRefs is the inverse of the reference pass: compiled ids back to authored
// names, from an id->name map rebuilt off each target group in every scope (the
// store is empty on decompile). Ids are unique, and the scope written beside a
// reference is never resolved, so the name is all there is to give back.
type decompileRefs struct {
	groups     []*engine.Node
	containers []string
	// maps is each target group's id->path map, built once: they span every scope.
	maps    map[string]map[string]string
	idField string
	// nameField is what this vocabulary calls the name of a resource, from the schema:
	// inverting a reference means finding the resource an id belongs to and writing what
	// it is CALLED, and the word for that is not this package's.
	nameField string
}

func (r *decompileRefs) Process(ct transform.Context[object.Refrence], scope object.Object[object.Refrence]) (object.Object[object.Refrence], error) {
	for _, g := range r.groups {
		groupKey, _ := g.Match.(string)
		if len(g.Children) == 0 {
			continue
		}
		iter := g.Children[0]
		refs := collectRefAttrs(iter.Attributes)
		// A nested group's entries carry references too. Only children marked Nested are
		// the resource's own data; a container's other children are scopes the scope
		// walk visits, and inverting them here too would invert every id twice.
		nested := iter.Nested && nestedHasRefs(iter.Children)
		if len(refs) == 0 && !nested {
			continue
		}

		groupObj, err := scope.At(groupKey)
		if err == object.ErrNotExist {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("fetching %s failed with %w", groupKey, err)
		}

		own, err := utils.ScopeName(ct, r.nameField)
		if err != nil {
			return nil, err
		}
		spelled := map[string]map[string]string{}
		getMap := func(target string) map[string]string {
			if m, ok := spelled[target]; ok {
				return m
			}
			if r.maps == nil {
				r.maps = map[string]map[string]string{}
			}
			paths, ok := r.maps[target]
			if !ok {
				paths = buildIdToPathMap(ct, r.containers, target, r.nameField)
				r.maps[target] = paths
			}
			m := make(map[string]string, len(paths))
			for id, at := range paths {
				m[id] = spell(own, at)
			}
			spelled[target] = m
			return m
		}

		for _, instName := range groupObj.Children() {
			if !keyedByIdentity(iter, r.idField, instName) {
				continue
			}
			sel := groupObj.Child(instName)
			for _, ra := range refs {
				if err := invertRefAttr(sel, ra, getMap); err != nil {
					return nil, err
				}
			}
			if !nested {
				continue
			}
			inst, err := sel.Object()
			if err != nil {
				return nil, fmt.Errorf("fetching %s/%s failed with %w", groupKey, instName, err)
			}
			if err := invertNestedRefs(inst, iter.Children, resourceGroups(iter, r.groups), r.idField, getMap); err != nil {
				return nil, err
			}
		}
	}
	return scope, nil
}

// nestedHasRefs reports a reference anywhere in a resource's own groups and blocks.
func nestedHasRefs(children []*engine.Node) bool {
	for _, c := range children {
		if !c.Nested || c.Sequence {
			continue
		}
		if engine.IsBlock(c) {
			if len(collectRefAttrs(c.Attributes)) > 0 || nestedHasRefs(c.Children) {
				return true
			}
			continue
		}
		if len(c.Children) > 0 && len(collectRefAttrs(c.Children[0].Attributes)) > 0 {
			return true
		}
	}
	return false
}

// invertNestedRefs turns the ids in a resource's own groups and blocks back into
// names. groups is the vocabulary's, for a container that also holds resources at one
// of these keys; inside a block nothing is held, so it is nil there.
func invertNestedRefs(inst object.Object[object.Refrence], children, groups []*engine.Node, idField string, getMap func(string) map[string]string) error {
	for _, c := range children {
		key, _ := c.Match.(string)
		if key == "" || !c.Nested || c.Sequence {
			continue
		}
		if engine.IsBlock(c) {
			sel := inst.Child(key)
			blockObj, err := sel.Object()
			if err == object.ErrNotExist {
				continue
			}
			if err != nil {
				return fmt.Errorf("fetching %s failed with %w", key, err)
			}
			for _, ra := range collectRefAttrs(c.Attributes) {
				if err := invertRefAttr(sel, ra, getMap); err != nil {
					return err
				}
			}
			if err := invertNestedRefs(blockObj, c.Children, nil, idField, getMap); err != nil {
				return err
			}
			continue
		}
		if len(c.Children) == 0 {
			continue
		}
		inner := collectRefAttrs(c.Children[0].Attributes)
		if len(inner) == 0 {
			continue
		}
		entries, err := inst.At(key)
		if err == object.ErrNotExist {
			continue
		}
		if err != nil {
			return fmt.Errorf("fetching %s failed with %w", key, err)
		}
		for _, entryName := range entries.Children() {
			// Under a container that is also a resource this key holds both: skip the
			// ones that are resources it holds, which the scope walk inverts.
			if heldUnder(groups, idField, key, entryName) {
				continue
			}
			entry := entries.Child(entryName)
			for _, ra := range inner {
				if err := invertRefAttr(entry, ra, getMap); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// buildIdToPathMap maps every compiled resource id in `group`, in every scope, to
// where it is: its scope's names and its own, slash-joined.
func buildIdToPathMap(ct transform.Context[object.Refrence], containers []string, group, nameField string) map[string]string {
	paths := map[string]string{}
	ctp := ct.Path()
	if len(ctp) == 0 {
		return paths
	}
	root, ok := ctp[0].(object.Object[object.Refrence])
	if !ok {
		return paths
	}
	var walk func(o object.Object[object.Refrence], scope string)
	walk = func(o object.Object[object.Refrence], scope string) {
		if groupObj, err := o.At(group); err == nil {
			for _, id := range groupObj.Children() {
				if name, err := groupObj.Child(id).GetString(nameField); err == nil {
					paths[id] = path.Join(scope, name)
				}
			}
		}
		for _, c := range containers {
			scopes, err := o.At(c)
			if err != nil {
				continue
			}
			for _, id := range scopes.Children() {
				inner, err := scopes.At(id)
				if err != nil {
					continue
				}
				if name, err := inner.GetString(nameField); err == nil {
					walk(inner, path.Join(scope, name))
				}
			}
		}
	}
	walk(root, "")
	return paths
}

// spell is how a reference written in scope own names what is at `at`: by its name
// in the same scope, by the path below own, and from the root otherwise.
func spell(own, at string) string {
	scope, name := path.Split(at)
	scope = strings.TrimSuffix(scope, "/")
	switch {
	case scope == own:
		return name
	case own == "":
		return at
	case strings.HasPrefix(scope, own+"/"):
		return strings.TrimPrefix(at, own+"/")
	}
	return "/" + at
}

// invertRefAttr maps a single ref attribute's compiled id(s) back to name(s) — the
// exact inverse of resolveRefAttr. A missing/nil value is a no-op.
func invertRefAttr(sel object.Selector[object.Refrence], ra refAttr, getMap func(string) map[string]string) error {
	holder, key, err := refHolder(sel, ra.segments)
	var val any
	if err == nil {
		val = holder.Get(key)
	}
	if err != nil {
		return nil
	}
	o, _ := sel.Object()
	kind := ra.kind(objectValues{o})
	m := getMap(kind)

	if ra.list {
		if val == nil {
			return nil
		}
		ids, ok := val.([]string)
		if !ok {
			return fmt.Errorf("%s is not a []string", ra.name())
		}
		names := make([]string, 0, len(ids))
		for _, id := range ids {
			name, ok := m[id]
			if !ok {
				return fmt.Errorf("%s ID %s not found", kind, id)
			}
			names = append(names, name)
		}
		holder.Set(key, names)
		return nil
	}

	// A resolved reference is the id alone; authored it is a path from where it is
	// written, given back the shortest way.
	id, isStr := val.(string)
	if !isStr || id == "" {
		return nil
	}
	name, ok := m[id]
	if !ok {
		return fmt.Errorf("%s ID %s not found", kind, id)
	}
	holder.Set(key, object.Refrence(name))
	return nil
}

// decompileApps swaps each container instance's compiled id key back to its
// name, restoring the id field. It does not recurse; the resource walks handle
// nested resources.
type decompileApps struct {
	containers         []string
	resources          map[string]bool
	idField, nameField string
}

func (a *decompileApps) Process(ct transform.Context[object.Refrence], o object.Object[object.Refrence]) (object.Object[object.Refrence], error) {
	for _, container := range a.containers {
		apps, err := o.At(container)
		if err == object.ErrNotExist {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("fetching %s failed with %w", container, err)
		}
		for _, id := range apps.Children() {
			sel := apps.Child(id)
			// Innermost first: a scope may hold scopes — of either kind — and renaming
			// this one before its children would move the subtree out from under the walk.
			if inner, err := sel.Object(); err == nil {
				if _, err := a.Process(ct, inner); err != nil {
					return nil, fmt.Errorf("renaming inside %s failed with %w", id, err)
				}
			}
			if a.resources[container] {
				continue // it is also a resource; decompileResource performs this inverse
			}
			if _, err := utils.RenameByName(sel, a.idField, a.nameField); err != nil {
				return nil, fmt.Errorf("renaming scope %s failed with %w", id, err)
			}
		}
	}
	return o, nil
}

// decompileResource runs the per-instance inverse projections over one resource
// group, at every scope via utils.Global.
type decompileResource struct {
	groupKey string
	iter     *engine.Node
	// groups is the vocabulary's top-level groups, for the one question a nested walk
	// has to ask under a container that is also a resource: is this entry at this key an
	// entry the kind declares, or a resource the container holds?
	groups             []*engine.Node
	idField, nameField string
	// nestedOnly runs the nested walk alone; otherwise the instance inverse alone.
	nestedOnly bool
}

func (ri *decompileResource) Process(ct transform.Context[object.Refrence], o object.Object[object.Refrence]) (object.Object[object.Refrence], error) {
	groupObj, err := o.At(ri.groupKey)
	if err == object.ErrNotExist {
		return o, nil
	}
	if err != nil {
		return nil, fmt.Errorf("fetching %s failed with %w", ri.groupKey, err)
	}
	for _, key := range groupObj.Children() {
		if !keyedByIdentity(ri.iter, ri.idField, key) {
			continue
		}
		sel := groupObj.Child(key)
		// A nested group's entries carry the same wire projections as the resource's own
		// attributes (an access entry's timeout), so the inverse walks them too.
		if !ri.nestedOnly {
			if err := applyInstanceInverse(sel, ri.iter, ri.idField, ri.nameField); err != nil {
				return nil, fmt.Errorf("%s %s: %w", ri.groupKey, key, err)
			}
			continue
		}
		if ri.iter.Nested {
			inst, err := sel.Object()
			if err != nil {
				return nil, fmt.Errorf("fetching %s %s failed with %w", ri.groupKey, key, err)
			}
			if err := applyNestedInverse(inst, ri.iter.Children, resourceGroups(ri.iter, ri.groups), ri.idField); err != nil {
				return nil, fmt.Errorf("%s %s: %w", ri.groupKey, key, err)
			}
		}
	}
	return o, nil
}

// applyNestedInverse undoes the wire projections on a resource's own child
// groups' entries, which have no id to swap. Only children marked Nested: a
// container's held resources are walked by the scope walk, and inverting them
// here too would run each scalar's codec twice.
func applyNestedInverse(inst object.Object[object.Refrence], children, groups []*engine.Node, idField string) error {
	for _, g := range children {
		key, _ := g.Match.(string)
		if engine.IsBlock(g) && g.Nested {
			if err := applyBlockInverse(inst, g, idField); err != nil {
				return err
			}
			continue
		}
		if key == "" || len(g.Children) == 0 || !g.Nested {
			continue
		}
		// A list compiles to one ordered VALUE rather than to children, so there is
		// nothing to walk and nothing was projected: dump writes it back as it stands.
		if g.Sequence {
			continue
		}
		groupObj, err := inst.At(key)
		if err == object.ErrNotExist {
			continue
		}
		if err != nil {
			return fmt.Errorf("fetching %s failed with %w", key, err)
		}
		iter := g.Children[0]
		for _, name := range groupObj.Children() {
			// One key, two things: skip the resources the container holds here, which
			// the scope walk inverts as the resources they are.
			if heldUnder(groups, idField, key, name) {
				continue
			}
			sel := groupObj.Child(name)
			for _, a := range iter.Attributes {
				if sc, ok := engine.ScalarOf(a); ok {
					holder, field := holderOf(sel, a)
					if err := sc.Format(holder, field); err != nil {
						return fmt.Errorf("%s/%s: %w", key, name, err)
					}
				}
			}
		}
	}
	return nil
}

// applyBlockInverse undoes a block's own wire projections, then those of the groups
// beneath it. Nothing is held inside a block, so its groups are walked without the
// vocabulary's.
func applyBlockInverse(inst object.Object[object.Refrence], b *engine.Node, idField string) error {
	key := b.Match.(string)
	sel := inst.Child(key)
	blockObj, err := sel.Object()
	if err == object.ErrNotExist {
		return nil
	}
	if err != nil {
		return fmt.Errorf("fetching %s failed with %w", key, err)
	}
	for _, a := range b.Attributes {
		if sc, ok := engine.ScalarOf(a); ok {
			holder, field := holderOf(sel, a)
			if err := sc.Format(holder, field); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
		}
	}
	if err := applyNestedInverse(blockObj, b.Children, nil, idField); err != nil {
		return fmt.Errorf("%s/%w", key, err)
	}
	return nil
}

// applyInstanceInverse runs the per-resource-instance projections in reverse:
// inlined-file drop, scalar reformat, then the id->name key swap.
func applyInstanceInverse(sel object.Selector[object.Refrence], iter *engine.Node, idField, nameField string) error {
	attrs := iter.Attributes

	// 0. Drop the key a pointed-at file was read into; the decompiler writes the
	// file itself back (interp.InlinedFiles).
	for _, a := range attrs {
		if into := engine.InlinedInto(a); into != "" {
			sel.Delete(into)
		}
	}

	// 1. scalar reformat: ns -> "20s", bytes -> "32GB" — the inverse codec each
	//    scalar term carries, so there is no per-scalar switch to keep in sync.
	for _, a := range attrs {
		if sc, ok := engine.ScalarOf(a); ok {
			holder, field := holderOf(sel, a)
			if err := sc.Format(holder, field); err != nil {
				return err
			}
		}
	}

	// 2. id->name key swap (inverse of RenameById): every keyed resource — i.e. every
	//    DefineIter carrying the identity attribute the schema names.
	if idField != "" && hasAttr(iter, idField) {
		if _, err := utils.RenameByName(sel, idField, nameField); err != nil {
			return fmt.Errorf("renaming by name failed with %w", err)
		}
	}

	return nil
}
