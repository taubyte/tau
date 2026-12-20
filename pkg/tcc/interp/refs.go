package interp

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp/utils"
	"github.com/taubyte/tau/pkg/tcc/object"
	"github.com/taubyte/tau/pkg/tcc/transform"
)

// resolveRefsInto resolves every Ref(...)-annotated attribute's name(s) to the target
// group's compiled id(s), against the name->id index CompileDriver populated, and
// logs every reference it follows as an edge: the ones it resolves, and the ones
// that keep what was written — a ByName reference, an entry keyed by its target —
// which it only looks up. One of those naming nothing is no edge, and no error: it
// was never the compile's to refuse. Wrapped in utils.Global, so it walks the root
// then each scope.
func resolveRefsInto(root *engine.Node, log *edgeLog) transform.Transformer[object.Refrence] {
	idField, nameField := engine.IdentityOf(root)
	containers := ContainerKeys(root)
	r := &resolveRefs{groups: root.Children, idField: idField, nameField: nameField, log: log, containers: map[string]bool{}}
	for _, key := range containers {
		r.containers[key] = true
	}
	return utils.Global(containers, r)
}

type resolveRefs struct {
	groups  []*engine.Node
	idField string
	// what the schema calls a resource's name: a reference is resolved through the
	// name->id index, and that index is keyed by it
	nameField string
	log       *edgeLog
	// refs is each node's references, read off its attributes the first time the walk
	// meets it: the walk meets one node once per instance.
	refs map[*engine.Node][]refAttr
	// containers is the kinds whose resources hold resources, under keys their own
	// entries may share.
	containers map[string]bool
}

// holdsResources is whether h is a resource whose groups hold resources beside its
// own entries.
func (r *resolveRefs) holdsResources(h holder) bool {
	return h.in == "" && len(h.blocks) == 0 && r.containers[h.kind]
}

func (r *resolveRefs) refsOf(n *engine.Node) []refAttr {
	refs, ok := r.refs[n]
	if !ok {
		refs = refAttrsOf(n.Attributes)
		if r.refs == nil {
			r.refs = map[*engine.Node][]refAttr{}
		}
		r.refs[n] = refs
	}
	return refs
}

// refAttr is a ref-carrying attribute paired with the compiled key it lives under.
type refAttr struct {
	// segments is the compiled key, one level of the object per entry.
	segments []string
	// authored is where it is written, for an error to point at.
	authored []string
	// list says the field holds MANY names rather than one — which is the attribute's
	// own type, not a second thing to declare.
	list bool
	spec engine.RefSpec
}

// name is the key as a person reads it, for an error message.
func (r refAttr) name() string { return strings.Join(r.segments, "/") }

// names is what the value says: one path, or a list of them.
func (r refAttr) names(val any) ([]string, error) {
	if r.list {
		list, ok := val.([]string)
		if !ok {
			return nil, fmt.Errorf("%s is not a []string", r.name())
		}
		return list, nil
	}
	name, ok := val.(string)
	if !ok {
		return nil, fmt.Errorf("%s is not a string", r.name())
	}
	if name == "" {
		return nil, nil
	}
	return []string{name}, nil
}

// kind is the group the reference points into: the Ref's, or the one its sibling names.
func (r refAttr) kind(v values) string {
	if r.spec.KindFrom == "" {
		return r.spec.Group
	}
	kind, _ := v.at(strings.Split(r.spec.KindFrom, "/")).(string)
	return kind
}

// values is what a reference and its siblings are read from: a compiled object, or an
// element of a list, which compiles to plain data.
type values interface {
	at(segments []string) any
}

type objectValues struct {
	o object.Object[object.Refrence]
}

func (v objectValues) at(segments []string) any {
	last := len(segments) - 1
	parent, err := v.o.Fetch(segments[:last]...)
	if err != nil {
		return nil
	}
	return parent.Get(segments[last])
}

type mapValues map[string]any

func (v mapValues) at(segments []string) any {
	cur := map[string]any(v)
	for _, seg := range segments[:len(segments)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			return nil
		}
		cur = next
	}
	return cur[segments[len(segments)-1]]
}

// ReferenceError is a reference naming nothing where it looks, said with the resource
// that wrote it: its kind, the scope it sits in and its name, and the field.
type ReferenceError struct {
	Kind, Scope, Name string
	Field             []string
	Err               error
}

func (e *ReferenceError) Error() string { return e.Err.Error() }

func (e *ReferenceError) Unwrap() error { return e.Err }

// holder is what wrote a reference the walk meets: a resource, or an entry of one of
// its groups or lists, and the blocks between that and the attribute. from is empty at
// a scope, where every instance met is a resource.
type holder struct {
	from, in, entry string
	ordered         bool
	blocks          []string
	// kind and res are the resource's, for an error to say whose reference it was.
	kind string
	res  object.Selector[object.Refrence]
}

// group is where a group under this holder sits, from the resource.
func (h holder) group(key string) string {
	var segs []string
	if h.in != "" {
		segs = append(segs, h.in, h.entry)
	}
	segs = append(segs, h.blocks...)
	return strings.Join(append(segs, key), "/")
}

func (h holder) block(key string) holder {
	h.blocks = append(slices.Clip(h.blocks), key)
	return h
}

func (h holder) entryOf(group, key string, ordered bool) holder {
	return holder{from: h.from, in: h.group(group), entry: key, ordered: ordered, kind: h.kind, res: h.res}
}

// authored is where a field is written, from the resource's document.
func (h holder) authored(field []string) []string {
	var out []string
	if h.in != "" {
		out = append(strings.Split(h.in, "/"), h.entry)
	}
	return append(append(out, h.blocks...), field...)
}

func (h holder) field(segments []string) string {
	return strings.Join(append(slices.Clip(h.blocks), segments...), "/")
}

func (h holder) edge(to, kind, field string, spec engine.RefSpec) Edge {
	return Edge{
		From: h.from, To: to, Kind: kind, In: h.in, Entry: h.entry, Ordered: h.ordered, Field: field,
		Inbound: spec.Inbound, Serves: spec.Serves, ByName: spec.ByName,
	}
}

// refHolder descends to the object a ref's value lives in, and the key it lives at.
//
// It never CREATES the levels on the way: a resource that did not write the block has no
// reference to resolve, and creating one would file an empty block on every resource of
// the kind — which then reads as "declared and empty" to everything downstream.
func refHolder(sel object.Selector[object.Refrence], segs []string) (object.Object[object.Refrence], string, error) {
	o, err := sel.Object()
	if err != nil {
		return nil, "", err
	}
	last := len(segs) - 1
	if last == 0 {
		return o, segs[0], nil
	}
	parent, err := o.Fetch(segs[:last]...)
	if err != nil {
		return nil, "", err
	}
	return parent, segs[last], nil
}

func (r *resolveRefs) Process(ct transform.Context[object.Refrence], scope object.Object[object.Refrence]) (object.Object[object.Refrence], error) {
	if err := r.resolveGroups(ct, scope, r.groups, holder{}); err != nil {
		return nil, err
	}
	return scope, nil
}

// resolveGroups resolves every Ref-annotated attribute of each group at this scope,
// then recurses into a nested resource's own groups with the SAME context — a nested
// group is data inside the resource, not a scope, so a reference written there
// resolves against the index of the scope the resource was authored in.
func (r *resolveRefs) resolveGroups(ct transform.Context[object.Refrence], scope object.Object[object.Refrence], groups []*engine.Node, h holder) error {
	for _, g := range groups {
		groupKey, _ := g.Match.(string)
		if engine.IsBlock(g) {
			if err := r.resolveBlock(ct, scope, g, h.block(groupKey)); err != nil {
				return err
			}
			continue
		}
		if len(g.Children) == 0 {
			continue
		}
		iter := g.Children[0]
		if g.Sequence {
			r.followList(ct, scope, groupKey, iter, h)
			continue
		}
		refs := r.refsOf(iter)
		keyRef, keyed := keyRefOf(iter)
		if len(refs) == 0 && !keyed && !iter.Nested {
			continue
		}

		groupObj, err := scope.At(groupKey)
		if err == object.ErrNotExist {
			continue
		}
		if err != nil {
			return fmt.Errorf("fetching %s failed with %w", groupKey, err)
		}

		for _, instName := range groupObj.Children() {
			if !keyedByIdentity(iter, r.idField, instName) {
				continue
			}
			at := holder{from: instName, kind: groupKey, res: groupObj.Child(instName)}
			if h.from != "" {
				// Under a key a container's resources share, those are not entries.
				if r.holdsResources(h) && heldUnder(r.groups, r.idField, groupKey, instName) {
					continue
				}
				at = h.entryOf(groupKey, instName, false)
			}
			sel := groupObj.Child(instName)
			for _, ra := range refs {
				if err := r.resolveRefAttr(ct, sel, ra, at); err != nil {
					return err
				}
			}
			if keyed {
				r.followKey(ct, sel, keyRef, instName, at)
			}
			// Only the groups the kind declares for ITSELF. A container's resource groups
			// are scopes and the scope walk visits them; descending into them here
			// resolved every reference in them twice, and the second pass read a name it
			// had already turned into an id.
			own := ownGroups(iter)
			if len(own) == 0 {
				continue
			}
			instObj, err := sel.Object()
			if err != nil {
				return fmt.Errorf("fetching %s/%s failed with %w", groupKey, instName, err)
			}
			if err := r.resolveGroups(ct, instObj, own, at); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveBlock resolves a block's own references and those of the groups beneath it,
// with the context of the resource holding it.
func (r *resolveRefs) resolveBlock(ct transform.Context[object.Refrence], scope object.Object[object.Refrence], b *engine.Node, h holder) error {
	key := b.Match.(string)
	sel := scope.Child(key)
	blockObj, err := sel.Object()
	if err == object.ErrNotExist {
		return nil
	}
	if err != nil {
		return fmt.Errorf("fetching %s failed with %w", key, err)
	}
	for _, ra := range r.refsOf(b) {
		if err := r.resolveRefAttr(ct, sel, ra, h); err != nil {
			return err
		}
	}
	if own := ownGroups(b); len(own) > 0 {
		return r.resolveGroups(ct, blockObj, own, h)
	}
	return nil
}

// followList follows the references in each element of a list. A list compiles to one
// plain value, so nothing in it is rewritten; only a ByName reference may be written in
// one (engine.DefineList), and it is looked up like any other.
func (r *resolveRefs) followList(ct transform.Context[object.Refrence], scope object.Object[object.Refrence], key string, iter *engine.Node, h holder) {
	if h.from == "" {
		return
	}
	list, _ := scope.Get(key).([]any)
	for i, el := range list {
		if m, ok := el.(map[string]any); ok {
			r.followIn(ct, mapValues(m), iter, h.entryOf(key, strconv.Itoa(i), true))
		}
	}
}

// followIn follows the references of one element and of the blocks in it.
func (r *resolveRefs) followIn(ct transform.Context[object.Refrence], v mapValues, n *engine.Node, h holder) {
	for _, ra := range r.refsOf(n) {
		if names, err := ra.names(v.at(ra.segments)); err == nil {
			r.follow(ct, names, ra.kind(v), h, h.field(ra.segments), ra.spec)
		}
	}
	for _, c := range n.Children {
		if !engine.IsBlock(c) {
			continue
		}
		key := c.Match.(string)
		if sub, ok := v[key].(map[string]any); ok {
			r.followIn(ct, mapValues(sub), c, h.block(key))
		}
	}
}

// followKey follows an entry filed under its target's name, or under a label of its
// own when the attribute the Ref names says where the target is.
func (r *resolveRefs) followKey(ct transform.Context[object.Refrence], sel object.Selector[object.Refrence], spec engine.RefSpec, key string, h holder) {
	name := key
	if spec.NameFrom != "" {
		if o, err := sel.Object(); err == nil {
			if written, _ := (objectValues{o}).at(strings.Split(spec.NameFrom, "/")).(string); written != "" {
				name = written
			}
		}
	}
	r.follow(ct, []string{name}, spec.Group, h, "", spec)
}

// follow logs an edge to each path that names something, and nothing for one that
// does not.
func (r *resolveRefs) follow(ct transform.Context[object.Refrence], names []string, kind string, h holder, field string, spec engine.RefSpec) {
	if h.from == "" || kind == "" || len(names) == 0 {
		return
	}
	own, err := utils.ScopeName(ct, r.nameField)
	if err != nil {
		return
	}
	for _, written := range names {
		scope, name := engine.RefPath(own, written)
		if id, err := utils.ResolveName(ct.Store(), scope, kind, name); err == nil {
			r.log.add(h.edge(id, kind, field, spec))
		}
	}
}

// nameOf is what the resource at res is called.
func (r *resolveRefs) nameOf(res object.Selector[object.Refrence]) string {
	o, err := res.Object()
	if err != nil {
		return ""
	}
	name, _ := o.Get(r.nameField).(string)
	return name
}

// keyRefOf is the reference an iterator's key is, when its entries are filed under
// what they point at.
func keyRefOf(iter *engine.Node) (engine.RefSpec, bool) {
	if iter.Key == nil {
		return engine.RefSpec{}, false
	}
	return engine.RefOf(iter.Key)
}

// refAttrsOf picks the Ref-annotated attributes off an iterator's attribute list,
// resolving each to the compiled wire key it will be found under.
func refAttrsOf(attrs []*engine.Attribute) []refAttr {
	var out []refAttr
	for _, a := range attrs {
		spec, ok := engine.RefOf(a)
		if !ok {
			continue
		}
		segments := engine.CompiledSegments(a)
		authored := engine.AuthoredPath(a)
		if authored == nil {
			authored = segments
		}
		out = append(out, refAttr{segments: segments, authored: authored, list: a.Type == engine.TypeStringSlice, spec: spec})
	}
	return out
}

// collectRefAttrs is the references among attrs whose value the compile rewrites to an
// id, and decompile back: every one but a ByName reference.
func collectRefAttrs(attrs []*engine.Attribute) []refAttr {
	var out []refAttr
	for _, ra := range refAttrsOf(attrs) {
		if !ra.spec.ByName {
			out = append(out, ra)
		}
	}
	return out
}

// resolveRefAttr resolves a single ref attribute on one resource instance: a list
// of paths to a list of ids, or one path to one id, each in exactly the scope it
// names (engine.RefPath). A missing/nil value is a no-op.
//
// A ByName reference is a reference for everyone who READS the schema and only
// followed here: the authored name is what the vocabulary keeps, and resolving it
// would rewrite a value the audit and the runtime expect to be a name.
func (r *resolveRefs) resolveRefAttr(ct transform.Context[object.Refrence], sel object.Selector[object.Refrence], ra refAttr, h holder) error {
	parent, key, err := refHolder(sel, ra.segments)
	if err != nil {
		return nil
	}
	val := parent.Get(key)
	if val == nil {
		return nil
	}
	names, err := ra.names(val)
	o, _ := sel.Object()
	kind := ra.kind(objectValues{o})
	if ra.spec.ByName {
		if err == nil {
			r.follow(ct, names, kind, h, h.field(ra.segments), ra.spec)
		}
		return nil
	}
	if err != nil || len(names) == 0 {
		return err
	}

	own, err := utils.ScopeName(ct, r.nameField)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(names))
	for _, written := range names {
		scope, name := engine.RefPath(own, written)
		id, err := utils.ResolveName(ct.Store(), scope, kind, name)
		if err != nil {
			return &ReferenceError{Kind: h.kind, Scope: own, Name: r.nameOf(h.res), Field: h.authored(ra.authored),
				Err: fmt.Errorf("resolving %s: %w", ra.name(), err)}
		}
		ids = append(ids, id)
		if h.from != "" {
			r.log.add(h.edge(id, kind, h.field(ra.segments), ra.spec))
		}
	}

	if ra.list {
		parent.Set(key, ids)
		return nil
	}
	// A RESOLVED REFERENCE IS AN ID, and nothing else. Ids are unique, so which KIND one
	// belongs to adds no information — it is already on the Ref — and a kind written
	// into the value is that same fact free to disagree with it, and so would the scope
	// the path named.
	parent.Set(key, object.Refrence(ids[0]))
	return nil
}
