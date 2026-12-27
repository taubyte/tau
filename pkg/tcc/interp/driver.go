package interp

import (
	"errors"
	"fmt"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp/utils"
	"github.com/taubyte/tau/pkg/tcc/object"
	"github.com/taubyte/tau/pkg/tcc/transform"
)

// CompileDriver walks the root and each scope alongside the
// DSL groups, reading the behavior off attribute/node annotations.
type CompileDriver struct {
	root *engine.Node
	env  Env

	// ids is each resource id the compile has promoted, and where: an id is its
	// resource's own within the compiled root.
	ids map[string]string
}

// ErrNotGiven is a compile not given an attribute the schema says it is given.
var ErrNotGiven = errors.New("tcc: not given to the compile")

// newCompileDriver builds a CompileDriver from the schema root node, whose
// attributes are the root scope's and whose children are the groups.
func newCompileDriver(root *engine.Node, env Env) transform.Transformer[object.Refrence] {
	return &CompileDriver{root: root, env: env}
}

func (d *CompileDriver) Process(ct transform.Context[object.Refrence], o object.Object[object.Refrence]) (object.Object[object.Refrence], error) {
	// Fork once with the root so the context path matches the
	// utils.Global(...) shape ([root]) — the name->id index keys derive from it.
	ctRoot := ct.Fork(o)
	d.ids = map[string]string{}

	// Root-scope attribute ops: wire drops and deferred validations declared on
	// the root node's own attributes.
	if err := d.applyRootOps(ctRoot, o, d.root.Attributes); err != nil {
		return nil, err
	}

	// Groups: resources (root scope) and the scope containers (id-promote
	// each instance, then recurse into its scope).
	if err := d.processGroups(ctRoot, o, d.root.Children, false, ""); err != nil {
		return nil, err
	}

	return o, nil
}

// processGroups runs each group at one scope, at the path a resource there is named
// under. In a hybrid container's scope its own entries and its held resources share
// a key, so they are told apart by id before anything runs: promoting a held
// resource deletes its id.
func (d *CompileDriver) processGroups(ct transform.Context[object.Refrence], scope object.Object[object.Refrence], groups []*engine.Node, mixed bool, at string) error {
	var own map[string]bool
	if mixed {
		own = ownEntries(scope, groups, d.root)
	}
	for _, g := range groups {
		if err := d.processGroup(ct, scope, g, mixed, own, at); err != nil {
			return err
		}
	}
	return nil
}

// ErrDuplicateID is two resources of one compiled root given one id.
var ErrDuplicateID = errors.New("tcc: two resources share an id")

// promote files a resource under its id, refusing an id another resource of the
// compiled root holds: everything that reads the compiled object would see one resource.
func (d *CompileDriver) promote(sel object.Selector[object.Refrence], at, groupKey, instName, idField, nameField string) (string, error) {
	place := at + groupKey + "/" + instName
	if d.ids == nil {
		d.ids = map[string]string{}
	}
	if v, err := sel.Get(idField); err == nil {
		if id, ok := v.(string); ok {
			if first, held := d.ids[id]; held {
				return "", fmt.Errorf("%w: %s is the id of both %s and %s; give one of them a new one", ErrDuplicateID, id, first, place)
			}
			d.ids[id] = place
		}
	}
	id, err := utils.RenameById(sel, instName, idField, nameField)
	if err != nil {
		return "", fmt.Errorf("promoting %s %s failed with %w", groupKey, instName, err)
	}
	return id, nil
}

// ownEntries is every "<group>/<entry>" in scope with no id: the entries a
// hybrid container declares for itself.
func ownEntries(scope object.Object[object.Refrence], groups []*engine.Node, root *engine.Node) map[string]bool {
	idField, _ := engine.IdentityOf(root)
	own := map[string]bool{}
	for _, g := range groups {
		key, _ := g.Match.(string)
		groupObj, err := scope.At(key)
		if err != nil {
			continue
		}
		for _, name := range groupObj.Children() {
			if v, err := groupObj.Child(name).Get(idField); err != nil || v == nil {
				own[key+"/"+name] = true
			}
		}
	}
	return own
}

func (d *CompileDriver) processGroup(ct transform.Context[object.Refrence], scope object.Object[object.Refrence], g *engine.Node, mixed bool, own map[string]bool, at string) error {
	if engine.IsBlock(g) {
		return d.processBlock(ct, scope, g, at)
	}
	groupKey, _ := g.Match.(string)
	if len(g.Children) == 0 {
		return nil
	}
	if g.Sequence {
		return nil
	}
	iter := g.Children[0]
	_, isResource := engine.ResourceOf(iter)

	groupObj, err := scope.At(groupKey)
	if err == object.ErrNotExist {
		return nil
	}
	if err != nil {
		return fmt.Errorf("fetching %s failed with %w", groupKey, err)
	}

	// A container group: each instance is id-promoted with no index, then its nested
	// resource groups are processed in its scope.
	if iter.Group && len(iter.Children) > 0 {
		idField, nameField := engine.IdentityOf(d.root)
		for _, instName := range groupObj.Children() {
			sel := groupObj.Child(instName)
			instObj, err := sel.Object()
			if err != nil {
				return fmt.Errorf("fetching %s/%s failed with %w", groupKey, instName, err)
			}
			if isResource {
				if err := applyInstanceOps(sel, iter.Attributes); err != nil {
					return fmt.Errorf("%s %s: %w", groupKey, instName, err)
				}
			}
			id, err := d.promote(sel, at, groupKey, instName, idField, nameField)
			if err != nil {
				return err
			}
			if isResource {
				if err := utils.IndexById(ct, groupKey, instName, id, nameField); err != nil {
					return fmt.Errorf("indexing %s %s failed with %w", groupKey, instName, err)
				}
			}
			if err := d.processGroups(ct.Fork(instObj), instObj, iter.Children, isResource && iter.Nested, at+groupKey+"/"+instName+"/"); err != nil {
				return err
			}
		}
		return nil
	}

	// A resource group: per-instance projections, id promotion, then the name->id
	// index. The identity attribute is the schema's (engine.Identity).
	idField, nameField := engine.IdentityOf(d.root)
	promote := idField != "" && hasAttr(iter, idField)
	for _, instName := range groupObj.Children() {
		sel := groupObj.Child(instName)
		if mixed && g.Nested != own[groupKey+"/"+instName] {
			continue
		}
		if err := applyInstanceOps(sel, iter.Attributes); err != nil {
			return fmt.Errorf("%s %s: %w", groupKey, instName, err)
		}
		if promote {
			idStr, err := d.promote(sel, at, groupKey, instName, idField, nameField)
			if err != nil {
				return err
			}
			if isResource {
				if err := utils.IndexById(ct, groupKey, instName, idStr, nameField); err != nil {
					return fmt.Errorf("indexing %s %s failed with %w", groupKey, instName, err)
				}
			}
		}

		// A nested resource's own groups are processed in the instance's object but the
		// enclosing scope's context, not forked: a nested group is data of the instance,
		// and names in it resolve where the resource was authored.
		if iter.Nested {
			instObj, err := sel.Object()
			if err != nil {
				return fmt.Errorf("fetching %s/%s failed with %w", groupKey, instName, err)
			}
			if err := d.processGroups(ct, instObj, iter.Children, false, at+groupKey+"/"+instName+"/"); err != nil {
				return err
			}
		}
	}
	return nil
}

// processBlock runs a block's own projections and then its groups, in the context of
// the resource holding it: a block is data of the resource, like its nested groups.
func (d *CompileDriver) processBlock(ct transform.Context[object.Refrence], scope object.Object[object.Refrence], b *engine.Node, at string) error {
	key := b.Match.(string)
	sel := scope.Child(key)
	blockObj, err := sel.Object()
	if err == object.ErrNotExist {
		return nil
	}
	if err != nil {
		return fmt.Errorf("fetching %s failed with %w", key, err)
	}
	if err := applyInstanceOps(sel, b.Attributes); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return d.processGroups(ct, blockObj, b.Children, false, at+key+"/")
}

// applyInstanceOps runs the per-resource-instance projections: each scalar term
// (Duration -> ns, Bytes -> bytes) parses its own value.
func applyInstanceOps(sel object.Selector[object.Refrence], attrs []*engine.Attribute) error {
	for _, a := range attrs {
		if sc, ok := engine.ScalarOf(a); ok {
			holder, field := holderOf(sel, a)
			if err := sc.Parse(holder, field); err != nil {
				return err
			}
		}
	}
	return nil
}

// holderOf is the selector a value actually sits under, and the key it sits at. A
// single-segment key is on the resource itself; a multi-segment one is a level down,
// because that is what Key("execution", "call") compiles to.
func holderOf(sel object.Selector[object.Refrence], a *engine.Attribute) (object.Selector[object.Refrence], string) {
	segments := engine.CompiledSegments(a)
	last := len(segments) - 1
	if last == 0 {
		return sel, segments[0]
	}
	o, err := sel.Object()
	if err != nil {
		return sel, a.Name
	}
	holder := o.Child(segments[0])
	for _, seg := range segments[1:last] {
		next, err := holder.Object()
		if err != nil {
			return sel, a.Name
		}
		holder = next.Child(seg)
	}
	return holder, segments[last]
}

// applyRootOps applies the root-scope attribute annotations: EmitValidation
// (push a deferred external validation keyed off the attribute's value) and
// WireDrop (delete the compiled key).
func (d *CompileDriver) applyRootOps(ct transform.Context[object.Refrence], o object.Object[object.Refrence], attrs []*engine.Attribute) error {
	for _, a := range attrs {
		if key := engine.GivenAs(a); key != "" {
			if len(attrValues(o, a)) > 0 {
				return fmt.Errorf("%s is given to the compile, not written in the root document: remove it", a.Name)
			}
			v := d.env[key]
			if v == "" {
				return fmt.Errorf("%w: %s", ErrNotGiven, a.Name)
			}
			o.Set(a.Name, v)
		}
		if ve, ok := a.Meta["emitValidation"].(engine.ValidationEmit); ok {
			// The same read emitAttrValidations does, by the path the key is, one value or
			// a list of them; absent emits nothing.
			for _, val := range attrValues(o, a) {
				store := ct.Store().Validators()
				vals := append(store.Get(), engine.NewNextValidation(ve.Key, val, ve.Validator, map[string]any{}))
				if _, err := store.Set(vals); err != nil {
					return fmt.Errorf("storing validations failed with %w", err)
				}
			}
		}
		if b, _ := a.Meta["wireDrop"].(bool); b {
			o.Delete(a.Name)
		}
		if sc, ok := engine.ScalarOf(a); ok {
			holder, field, err := rootHolderOf(o, a)
			if err != nil {
				return err
			}
			if holder != nil {
				if err := sc.Parse(holder, field); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// rootHolderOf is the selector a root attribute's value sits under, and the key it
// sits at, as holderOf is a resource's: nil when the document writes no block for
// it. The root is no selector, so a scalar on it sits in a block, as
// Key("artifacts", "size") does; one written on the root itself is refused rather
// than carried unconverted.
func rootHolderOf(o object.Object[object.Refrence], a *engine.Attribute) (object.Selector[object.Refrence], string, error) {
	segments := engine.CompiledSegments(a)
	last := len(segments) - 1
	if last == 0 {
		return nil, "", fmt.Errorf("%s is a scalar at the top of the root, which has no holder to convert it in: put it in a block", a.Name)
	}
	holder := o.Child(segments[0])
	for _, seg := range segments[1:last] {
		next, err := holder.Object()
		if err != nil {
			return nil, "", nil
		}
		holder = next.Child(seg)
	}
	return holder, segments[last], nil
}

func hasAttr(n *engine.Node, name string) bool {
	for _, a := range n.Attributes {
		if a.Name == name {
			return true
		}
	}
	return false
}
