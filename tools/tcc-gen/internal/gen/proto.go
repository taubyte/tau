package gen

import (
	"bytes"
	"fmt"
	"go/format"
	"hash/fnv"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
)

// A schema's compiled object on the wire: one message per resource, block and
// group entry the schema declares, a field per key, read off the DSL alone. The
// root holds every resource by its identity, and so does every resource that is
// a scope. The records a compile writes beside the object are interp's own types,
// read off those types.
//
// The mapper is the one walk of the compiled object, run once per compile: every
// key it meets is one the schema declares, of the type declared, or the object is
// refused with where.

// Wire is where one schema's compiled object is generated to.
type Wire struct {
	// Proto is the .proto file and Package its proto package.
	Proto, Package string
	// GoImport is the Go package protoc-gen-go makes of it.
	GoImport string
	// Mapper is the Go file the mapper is written to, in package MapperPackage,
	// and MapperTests its tests.
	Mapper, MapperPackage, MapperTests string
	// Kernel is the Go file the check of a compiled object is written to, in
	// MapperPackage beside the mapper, and KernelTests its tests.
	Kernel, KernelTests string
}

const (
	compiledMessage = "Compiled"
	rootMessage     = "Root"
	stringsMessage  = "Strings"
)

// wireTypes is the model of a compiled object: the root and every resource, each
// with the resources it holds.
type wireTypes struct {
	*model
	holds   map[*typeDef][]string
	kind    map[string]*typeDef
	records []reflect.Type
	// pkg qualifies every message a field names: protoc names a map field's entry
	// `<Field>Entry` inside its message, which would shadow a message of that name.
	pkg string
}

func (w *wireTypes) ref(name string) string { return "." + w.pkg + "." + name }

// resourceGroups is every group under root whose entries carry the schema's
// identity: the groups a compiled object keys by id.
func resourceGroups(root *engine.Node) resources {
	id, _ := engine.IdentityOf(root)
	r := resources{kinds: named{}, id: id}
	for _, g := range root.Children {
		if name := childName(g); name != "" && len(g.Children) == 1 && r.carries(g.Children[0]) {
			r.kinds[name] = true
		}
	}
	return r
}

// resources is the resource groups of a schema, and the identity their entries carry.
type resources struct {
	kinds named
	id    string
}

func (r resources) carries(n *engine.Node) bool {
	for _, a := range n.Attributes {
		if a != nil && r.id != "" && a.Name == r.id && len(a.Segments) <= 1 {
			return true
		}
	}
	return false
}

func (r resources) Holds(c *engine.Node) bool {
	return r.kinds[childName(c)] && c.Group && len(c.Children) == 1 && r.carries(c.Children[0])
}

// heldBy is the resource groups n holds, sorted, looking through what is neither
// a block nor a group, as shapeOf does.
func heldBy(n *engine.Node, held engine.Holds) []string {
	var out []string
	var walk func(n *engine.Node)
	walk = func(n *engine.Node) {
		for _, c := range n.Children {
			name := childName(c)
			switch {
			case held.Holds(c):
				out = append(out, name)
			case engine.IsBlock(c) && name != "":
			case c.Group && name != "" && len(c.Children) == 1:
			default:
				walk(c)
			}
		}
	}
	walk(n)
	sort.Strings(out)
	return out
}

func buildWire(root *engine.Node, pkg string) (*wireTypes, error) {
	held := resourceGroups(root)
	owners := []owner{{name: "root", node: root}}
	for _, g := range root.Children {
		if name := childName(g); held.kinds[name] {
			owners = append(owners, owner{name: name, node: g.Children[0]})
		}
	}
	if twice := declaredTwice(owners, held); len(twice) > 0 {
		return nil, fmt.Errorf("tcc-gen: the DSL declares one key two ways, so a compiled object cannot say which it holds:\n  %s", strings.Join(twice, "\n  "))
	}
	w := &wireTypes{model: &model{taken: map[string]bool{compiledMessage: true, stringsMessage: true}}, holds: map[*typeDef][]string{}, kind: map[string]*typeDef{}, pkg: pkg}
	for _, r := range interp.Records {
		w.collect(r.Type)
	}
	for _, t := range w.records {
		w.model.taken[t.Name()] = true
	}
	w.build(owners, held)
	for _, t := range w.order {
		if t.role == "kind" {
			w.kind[t.key] = t
			w.holds[t] = heldBy(t.node, held)
		}
	}
	return w, nil
}

// declaredTwice is every key a node declares both as a group and as something
// else: a value, or a block of values.
func declaredTwice(owners []owner, held engine.Holds) []string {
	var out []string
	var check func(name string, fields []Located, groups []Group)
	check = func(name string, fields []Located, groups []Group) {
		at := map[string]bool{}
		for _, l := range fields {
			at[l.Key[0]] = true
		}
		for _, g := range groups {
			if len(g.At) == 0 && at[g.Key] {
				out = append(out, fmt.Sprintf("%s: %q is a group and a value or block", name, g.Key))
			}
			check(name+"/"+g.Key, g.Fields, g.Groups)
		}
	}
	for _, o := range owners {
		fields, groups := shapeOf(o.node, held)
		check(o.name, fields, groups)
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// collect notes every struct a record holds, once, in the order met.
func (w *wireTypes) collect(t reflect.Type) {
	switch t.Kind() {
	case reflect.Map, reflect.Slice:
		w.collect(t.Elem())
	case reflect.Struct:
		for _, have := range w.records {
			if have == t {
				return
			}
		}
		w.records = append(w.records, t)
		for i := range t.NumField() {
			w.collect(t.Field(i).Type)
		}
	}
}

// jsonKey is a struct field's key in the compiled object.
func jsonKey(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if name == "" {
		panic(fmt.Sprintf("tcc-gen: record field %s.%s has no key", f.Type, f.Name))
	}
	return name
}

func isStrings(t reflect.Type) bool {
	return t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.String
}

// recordProto is a record's Go type as a proto type.
func (w *wireTypes) recordProto(t reflect.Type) string {
	switch {
	case t.Kind() == reflect.String:
		return "string"
	case t.Kind() == reflect.Bool:
		return "bool"
	case t.Kind() == reflect.Struct:
		return w.ref(t.Name())
	case isStrings(t):
		return "repeated string"
	case t.Kind() == reflect.Slice:
		return "repeated " + w.recordProto(t.Elem())
	case t.Kind() == reflect.Map && isStrings(t.Elem()):
		return "map<string, " + w.ref(stringsMessage) + ">"
	case t.Kind() == reflect.Map:
		return "map<string, " + w.recordProto(t.Elem()) + ">"
	}
	panic(fmt.Sprintf("tcc-gen: a record holds %s, which has no wire form", t))
}

// field is one field of a generated message.
type field struct {
	name  string // the proto field's name
	gname string // the Go struct field protoc-gen-go makes of it
	rel   []string
	mem   *member
	held  string // a resource group this one holds
	// shared is the held field declared at this one's key too: the engine merges
	// the two declarations into one map. An entry carrying by, which this one's
	// entries require and the held kind never declares, is this one's.
	shared *field
	by     []string
}

// relative is a member's key from the type holding it: a block's members are
// addressed from the resource, under the block's own key.
func relative(t *typeDef, mem member) []string {
	if t.role == "block" {
		return mem.key[1:]
	}
	return mem.key
}

func protoName(rel []string) string {
	if len(rel) == 0 {
		return "value"
	}
	var b strings.Builder
	for i, seg := range rel {
		if i > 0 {
			b.WriteByte('_')
		}
		for _, r := range strings.ToLower(seg) {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
				continue
			}
			b.WriteByte('_')
		}
	}
	s := b.String()
	if s[0] >= '0' && s[0] <= '9' {
		s = "f_" + s
	}
	return s
}

// goFieldName is what protoc-gen-go names a field, past the methods every message
// has: its camel case, which takes an underscore before a lower-case letter off
// and capitalises the letter.
func goFieldName(name string) string {
	g := goCamelCase(name)
	switch g {
	case "Reset", "String", "ProtoMessage", "ProtoReflect", "Descriptor":
		g += "_"
	}
	return g
}

func (w *wireTypes) fields(t *typeDef) []field {
	var out []field
	seen := map[string]bool{}
	add := func(f field) {
		if seen[f.name] {
			panic(fmt.Sprintf("tcc-gen: %s has two fields named %s", t.name, f.name))
		}
		seen[f.name] = true
		f.gname = goFieldName(f.name)
		out = append(out, f)
	}
	for i := range t.members {
		mem := &t.members[i]
		rel := relative(t, *mem)
		add(field{name: protoName(rel), rel: rel, mem: mem})
	}
	for _, kind := range w.holds[t] {
		name := protoName([]string{kind})
		if seen[name] {
			name = protoName([]string{kind, "held"})
		}
		add(field{name: name, rel: []string{kind}, held: kind})
	}
	return out
}

func protoScalar(read string) string {
	switch read {
	case "Strings":
		return "repeated string"
	case "Bool":
		return "bool"
	case "Int", "Duration":
		return "int64"
	case "Float":
		return "double"
	}
	return "string"
}

func (w *wireTypes) protoType(f field) string {
	switch {
	case f.held != "":
		return "map<string, " + w.ref(w.kind[f.held].name) + ">"
	case f.mem.loc != nil:
		if optional(*f.mem.loc) {
			return "optional " + protoScalar(f.mem.loc.Read)
		}
		return protoScalar(f.mem.loc.Read)
	case f.mem.sub.role == "block":
		return w.ref(f.mem.sub.name)
	case f.mem.sub.list:
		return "repeated " + w.ref(f.mem.sub.name)
	}
	return "map<string, " + w.ref(f.mem.sub.name) + ">"
}

func docOf(t *typeDef) string {
	switch t.role {
	case "kind":
		if t.key == "root" {
			return "the compiled object's root: its own fields and every resource under it"
		}
		return "one " + t.key + ", by its identity"
	case "block":
		return fmt.Sprintf("the %q block of %s", t.key, ownerNames(t))
	}
	how := "keyed by name"
	if t.list {
		how = "in the order written"
	}
	return fmt.Sprintf("one entry of %q in %s, %s", t.key, ownerNames(t), how)
}

// RenderProto is the compiled object's message and every message it holds.
//
// A field's number is a hash of its name, never its place among the keys, so a key
// added to or dropped from the schema leaves every other field's number as it was:
// bytes one generator wrote decode under the next. Two names of one message
// hashing to one number stop the generator, naming both.
func RenderProto(root *engine.Node, wire Wire) ([]byte, error) {
	w, err := buildWire(root, wire.Package)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated by tcc-gen from the DSL. DO NOT EDIT.\n\nsyntax = \"proto3\";\n\npackage %s;\n", wire.Package)

	compiled := []protoField{{w.ref(rootMessage), protoName([]string{interp.ObjectKey})}}
	for _, r := range interp.Records {
		compiled = append(compiled, protoField{w.recordProto(r.Type), protoName([]string{r.Key})})
	}
	msgs := []protoMessage{
		{compiledMessage, "one compiled object and the records the compile wrote beside it", compiled},
		{stringsMessage, "a list of strings where a field cannot be one", []protoField{{"repeated string", "values"}}},
	}
	for _, t := range w.records {
		m := protoMessage{t.Name(), "interp's record of that name", nil}
		for i := range t.NumField() {
			f := t.Field(i)
			m.fields = append(m.fields, protoField{w.recordProto(f.Type), protoName([]string{jsonKey(f)})})
		}
		msgs = append(msgs, m)
	}
	for _, t := range w.order {
		m := protoMessage{t.name, docOf(t), nil}
		for _, f := range w.fields(t) {
			m.fields = append(m.fields, protoField{w.protoType(f), f.name})
		}
		msgs = append(msgs, m)
	}
	for _, m := range msgs {
		if err := m.render(&b); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

type protoField struct{ typ, name string }

type protoMessage struct {
	name, doc string
	fields    []protoField
}

func (m protoMessage) render(b *bytes.Buffer) error {
	fmt.Fprintf(b, "\n// %s is %s.\nmessage %s {\n", m.name, m.doc, m.name)
	numbered := map[int]string{}
	for _, f := range m.fields {
		n := fieldNumber(f.name)
		if other, ok := numbered[n]; ok {
			return fmt.Errorf("tcc-gen: %s's fields %s and %s hash to one field number, %d", m.name, other, f.name, n)
		}
		numbered[n] = f.name
		fmt.Fprintf(b, "  %s %s = %d;\n", f.typ, f.name, n)
	}
	b.WriteString("}\n")
	return nil
}

// fieldNumber is a field's number: its name's hash, over every number proto
// allows past the range it reserves for itself.
func fieldNumber(name string) int {
	const (
		most               = 1<<29 - 1
		reserved, reserves = 19000, 1000
	)
	h := fnv.New32a()
	h.Write([]byte(name))
	n := int(h.Sum32()%(most-reserves)) + 1
	if n >= reserved {
		n += reserves
	}
	return n
}

// RenderMapper is Map: a compiled object into its message.
func RenderMapper(root *engine.Node, wire Wire) ([]byte, error) {
	w, err := buildWire(root, wire.Package)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated by tcc-gen from the DSL. DO NOT EDIT.\n\npackage %s\n\n", wire.MapperPackage)
	fmt.Fprintf(&b, "import (\n\t\"strconv\"\n\n\tpb %q\n\t\"github.com/taubyte/tau/pkg/tcc/mapping\"\n\t\"github.com/taubyte/tau/pkg/tcc/object\"\n)\n\n", wire.GoImport)

	var objects bytes.Buffer
	fmt.Fprintf(&objects, "\t\tcase %q:\n\t\t\tx, err := map%s(c, k)\n%s\t\t\tout.%s = x\n", interp.ObjectKey, rootMessage, fail, goFieldName(protoName([]string{interp.ObjectKey})))
	for _, r := range interp.Records {
		fmt.Fprintf(&objects, "\t\tcase %q:\n", r.Key)
		w.recordInto(&objects, r.Type, "c", "k", "out."+goFieldName(protoName([]string{r.Key})))
	}
	fmt.Fprintf(&b, "// Map is a compiled object as its message.\nfunc Map(o object.Object[object.Refrence]) (*pb.%s, error) {\n\treturn MapSource(mapping.Object(o))\n}\n\n", compiledMessage)
	fmt.Fprintf(&b, "// MapSource is Map over any source of a compiled object: one decoded, or a\n// region's view of one.\nfunc MapSource(s mapping.Source) (*pb.%s, error) {\n\tat := \"\"\n\tout := &pb.%s{}\n", compiledMessage, compiledMessage)
	writeArms(&b, "", objects.String())
	b.WriteString("\treturn out, nil\n}\n\n")

	for _, t := range w.records {
		w.renderRecord(&b, t)
	}
	for _, t := range w.order {
		w.renderMap(&b, t)
	}
	if !bytes.Contains(b.Bytes(), []byte("strconv.")) {
		b = *bytes.NewBuffer(bytes.Replace(b.Bytes(), []byte("\t\"strconv\"\n\n"), nil, 1))
	}
	out, err := format.Source(b.Bytes())
	if err != nil {
		return nil, fmt.Errorf("mapper: %w\n%s", err, b.Bytes())
	}
	return out, nil
}

const fail = "\t\t\tif err != nil {\n\t\t\t\treturn nil, err\n\t\t\t}\n"

// recordInto maps the node src, at path at, holding a record of Go type t, into set.
func (w *wireTypes) recordInto(b *bytes.Buffer, t reflect.Type, src, at, set string) {
	switch {
	case t.Kind() == reflect.Struct:
		fmt.Fprintf(b, "\t\t\tx, err := map%s(%s, %s)\n%s\t\t\t%s = x\n", t.Name(), src, at, fail, set)
	case t.Kind() == reflect.Map && isStrings(t.Elem()):
		fmt.Fprintf(b, "\t\t\tif err := mapping.Leaf(%s, %s); err != nil {\n\t\t\t\treturn nil, err\n\t\t\t}\n", src, at)
		fmt.Fprintf(b, "\t\t\t%s = map[string]*pb.%s{}\n\t\t\tfor key, v := range %s.Values() {\n\t\t\t\tl, err := mapping.Strings(v, mapping.Under(%s, key))\n\t\t\t\tif err != nil {\n\t\t\t\t\treturn nil, err\n\t\t\t\t}\n\t\t\t\t%s[key] = &pb.%s{Values: l}\n\t\t\t}\n", set, stringsMessage, src, at, set, stringsMessage)
	case t.Kind() == reflect.Map && t.Elem().Kind() == reflect.Struct:
		fmt.Fprintf(b, "\t\t\tif err := mapping.Branch(%s, %s); err != nil {\n\t\t\t\treturn nil, err\n\t\t\t}\n", src, at)
		fmt.Fprintf(b, "\t\t\t%s = map[string]*pb.%s{}\n\t\t\tfor key, e := range %s.Objects() {\n\t\t\t\tx, err := map%s(e, mapping.Under(%s, key))\n\t\t\t\tif err != nil {\n\t\t\t\t\treturn nil, err\n\t\t\t\t}\n\t\t\t\t%s[key] = x\n\t\t\t}\n", set, t.Elem().Name(), src, t.Elem().Name(), at, set)
	default:
		panic(fmt.Sprintf("tcc-gen: a record node holds %s", t))
	}
}

// renderRecord maps one of interp's record structs, field by field.
func (w *wireTypes) renderRecord(b *bytes.Buffer, t reflect.Type) {
	fmt.Fprintf(b, "func map%s(s mapping.Source, at string) (*pb.%s, error) {\n\tout := &pb.%s{}\n", t.Name(), t.Name(), t.Name())
	var values, objects bytes.Buffer
	for i := range t.NumField() {
		f := t.Field(i)
		key := jsonKey(f)
		set := "out." + goFieldName(protoName([]string{key}))
		switch {
		case f.Type.Kind() == reflect.String:
			fmt.Fprintf(&values, "\t\tcase %q:\n\t\t\tx, err := mapping.Text(v, mapping.Under(at, k))\n%s\t\t\t%s = x\n", key, fail, set)
		case f.Type.Kind() == reflect.Bool:
			fmt.Fprintf(&values, "\t\tcase %q:\n\t\t\tx, err := mapping.Bool(v, mapping.Under(at, k))\n%s\t\t\t%s = x\n", key, fail, set)
		case isStrings(f.Type):
			fmt.Fprintf(&values, "\t\tcase %q:\n\t\t\tx, err := mapping.Strings(v, mapping.Under(at, k))\n%s\t\t\t%s = x\n", key, fail, set)
		case f.Type.Kind() == reflect.Slice:
			fmt.Fprintf(&values, "\t\tcase %q:\n\t\t\titems, err := mapping.Entries(v, mapping.Under(at, k))\n%s", key, fail)
			fmt.Fprintf(&values, "\t\t\tfor i, e := range items {\n\t\t\t\tx, err := map%s(e, mapping.Under(mapping.Under(at, k), strconv.Itoa(i)))\n\t\t\t\tif err != nil {\n\t\t\t\t\treturn nil, err\n\t\t\t\t}\n\t\t\t\t%s = append(%s, x)\n\t\t\t}\n", f.Type.Elem().Name(), set, set)
		default:
			fmt.Fprintf(&objects, "\t\tcase %q:\n", key)
			w.recordInto(&objects, f.Type, "c", "mapping.Under(at, k)", set)
		}
	}
	writeArms(b, values.String(), objects.String())
	b.WriteString("\treturn out, nil\n}\n\n")
}

// writeArms is the two walks of one node, s at path at: its values, then the
// nodes under it. A walk with no case refuses anything it meets.
func writeArms(b *bytes.Buffer, values, objects string) {
	if values != "" {
		fmt.Fprintf(b, "\tfor k, v := range s.Values() {\n\t\tswitch k {\n%s\t\tdefault:\n\t\t\treturn nil, mapping.Undeclared(mapping.Under(at, k))\n\t\t}\n\t}\n", values)
	} else {
		b.WriteString("\tif err := mapping.Branch(s, at); err != nil {\n\t\treturn nil, err\n\t}\n")
	}
	if objects != "" {
		fmt.Fprintf(b, "\tfor k, c := range s.Objects() {\n\t\tswitch k {\n%s\t\tdefault:\n\t\t\treturn nil, mapping.Undeclared(mapping.Under(at, k))\n\t\t}\n\t}\n", objects)
	} else {
		b.WriteString("\tif err := mapping.Leaf(s, at); err != nil {\n\t\treturn nil, err\n\t}\n")
	}
}

// trie is a type's fields by their relative keys: a key path runs through nodes
// that are not types of their own.
type trie struct {
	kids map[string]*trie
	f    *field
}

func (w *wireTypes) trieOf(t *typeDef) (*trie, *field) {
	root := &trie{kids: map[string]*trie{}}
	var value *field
	fs := w.fields(t)
	for i := range fs {
		f := &fs[i]
		if len(f.rel) == 0 {
			value = f
			continue
		}
		at := root
		for _, seg := range f.rel {
			if at.f != nil {
				panic(fmt.Sprintf("tcc-gen: %s's key %s sits under a value", t.name, strings.Join(f.rel, "/")))
			}
			next, ok := at.kids[seg]
			if !ok {
				next = &trie{kids: map[string]*trie{}}
				at.kids[seg] = next
			}
			at = next
		}
		if f.held != "" && at.f != nil && at.f.held == "" && at.f.mem.sub != nil && at.f.mem.sub.role == "entry" && !at.f.mem.sub.list {
			by := w.tells(at.f.mem.sub, w.kind[f.held])
			if by == nil {
				panic(fmt.Sprintf("tcc-gen: %s's key %s holds %s resources and entries, and no field the entries require is one the kind lacks, so nothing tells them apart", t.name, strings.Join(f.rel, "/"), f.held))
			}
			at.f.shared, at.f.by = f, by
			continue
		}
		if at.f != nil || len(at.kids) > 0 {
			panic(fmt.Sprintf("tcc-gen: %s's key %s is both a value and a node", t.name, strings.Join(f.rel, "/")))
		}
		at.f = f
	}
	return root, value
}

func (w *wireTypes) renderMap(b *bytes.Buffer, t *typeDef) {
	root, value := w.trieOf(t)
	fmt.Fprintf(b, "func map%s(s mapping.Source, at string) (*pb.%s, error) {\n\tout := &pb.%s{}\n\tif err := fill%s(s, at, out); err != nil {\n\t\treturn nil, err\n\t}\n\treturn out, nil\n}\n\n", t.name, t.name, t.name, t.name)
	if value != nil {
		read, _ := scalarRead(*value.mem.loc)
		fmt.Fprintf(b, "// value%s is %s written as its one value.\nfunc value%s(v any, at string) (*pb.%s, error) {\n\tx, err := %s(v, at)\n\tif err != nil {\n\t\treturn nil, err\n\t}\n\treturn &pb.%s{%s: x}, nil\n}\n\n", t.name, t.name, t.name, t.name, read, t.name, value.gname)
	}
	w.renderFill(b, t, root, nil)
}

// renderFill is one node of t's trie, at path from t's own node.
func (w *wireTypes) renderFill(b *bytes.Buffer, t *typeDef, n *trie, path []string) {
	fmt.Fprintf(b, "func fill%s(s mapping.Source, at string, out *pb.%s) error {\n", t.name+goIdent(strings.Join(path, "/")), t.name)
	keys := make([]string, 0, len(n.kids))
	for k := range n.kids {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var values, objects bytes.Buffer
	var deeper []string
	for _, k := range keys {
		kid := n.kids[k]
		if kid.f == nil {
			next := append(append([]string{}, path...), k)
			fmt.Fprintf(&objects, "\t\tcase %q:\n\t\t\tif err := fill%s(c, mapping.Under(at, k), out); err != nil {\n\t\t\t\treturn nil, err\n\t\t\t}\n", k, t.name+goIdent(strings.Join(next, "/")))
			deeper = append(deeper, k)
			continue
		}
		w.arm(&values, &objects, *kid.f, k)
	}
	var body bytes.Buffer
	writeArms(&body, values.String(), objects.String())
	b.WriteString(strings.ReplaceAll(body.String(), "return nil, ", "return "))
	b.WriteString("\treturn nil\n}\n\n")
	for _, k := range deeper {
		w.renderFill(b, t, n.kids[k], append(append([]string{}, path...), k))
	}
}

func scalarRead(l Located) (string, bool) {
	switch l.Read {
	case "Strings":
		return "mapping.Strings", false
	case "Bool":
		return "mapping.Bool", optional(l)
	case "Int", "Duration":
		return "mapping.Int", optional(l)
	case "Float":
		return "mapping.Float", optional(l)
	}
	return "mapping.Text", false
}

// arm is one field's case: in the walk of values, of nodes, or of both for a block
// that may be written as its one value.
func (w *wireTypes) arm(values, objects *bytes.Buffer, f field, k string) {
	set := "out." + f.gname
	at := "mapping.Under(at, k)"
	switch {
	case f.shared != nil:
		held, kept := w.kind[f.shared.held].name, "out."+f.shared.gname
		fmt.Fprintf(objects, "\t\tcase %q:\n\t\t\tif err := mapping.Branch(c, %s); err != nil {\n\t\t\t\treturn nil, err\n\t\t\t}\n", k, at)
		fmt.Fprintf(objects, "\t\t\t%s = map[string]*pb.%s{}\n\t\t\t%s = map[string]*pb.%s{}\n", set, f.mem.sub.name, kept, held)
		fmt.Fprintf(objects, "\t\t\tfor key, e := range c.Objects() {\n\t\t\t\tif mapping.Carries(e, %s) {\n", quoted(f.by))
		fmt.Fprintf(objects, "\t\t\t\t\tx, err := map%s(e, mapping.Under(%s, key))\n\t\t\t\t\tif err != nil {\n\t\t\t\t\t\treturn nil, err\n\t\t\t\t\t}\n\t\t\t\t\t%s[key] = x\n\t\t\t\t\tcontinue\n\t\t\t\t}\n", f.mem.sub.name, at, set)
		fmt.Fprintf(objects, "\t\t\t\tx, err := map%s(e, mapping.Under(%s, key))\n\t\t\t\tif err != nil {\n\t\t\t\t\treturn nil, err\n\t\t\t\t}\n\t\t\t\t%s[key] = x\n\t\t\t}\n", held, at, kept)
	case f.held != "" || (f.mem.sub != nil && f.mem.sub.role == "entry" && !f.mem.sub.list):
		name := ""
		if f.held != "" {
			name = w.kind[f.held].name
		} else {
			name = f.mem.sub.name
		}
		fmt.Fprintf(objects, "\t\tcase %q:\n\t\t\tif err := mapping.Branch(c, %s); err != nil {\n\t\t\t\treturn nil, err\n\t\t\t}\n", k, at)
		fmt.Fprintf(objects, "\t\t\t%s = map[string]*pb.%s{}\n\t\t\tfor key, e := range c.Objects() {\n\t\t\t\tx, err := map%s(e, mapping.Under(%s, key))\n\t\t\t\tif err != nil {\n\t\t\t\t\treturn nil, err\n\t\t\t\t}\n\t\t\t\t%s[key] = x\n\t\t\t}\n", set, name, name, at, set)
	case f.mem.sub != nil && f.mem.sub.list:
		fmt.Fprintf(values, "\t\tcase %q:\n\t\t\titems, err := mapping.Entries(v, %s)\n%s", k, at, fail)
		fmt.Fprintf(values, "\t\t\tfor i, e := range items {\n\t\t\t\tx, err := map%s(e, mapping.Under(%s, strconv.Itoa(i)))\n\t\t\t\tif err != nil {\n\t\t\t\t\treturn nil, err\n\t\t\t\t}\n\t\t\t\t%s = append(%s, x)\n\t\t\t}\n", f.mem.sub.name, at, set, set)
	case f.mem.sub != nil:
		fmt.Fprintf(objects, "\t\tcase %q:\n\t\t\tx, err := map%s(c, %s)\n%s\t\t\t%s = x\n", k, f.mem.sub.name, at, fail, set)
		if w.hasValue(f.mem.sub) {
			fmt.Fprintf(values, "\t\tcase %q:\n\t\t\tx, err := value%s(v, %s)\n%s\t\t\t%s = x\n", k, f.mem.sub.name, at, fail, set)
		}
	default:
		read, ptr := scalarRead(*f.mem.loc)
		fmt.Fprintf(values, "\t\tcase %q:\n\t\t\tx, err := %s(v, %s)\n%s", k, read, at, fail)
		if ptr {
			fmt.Fprintf(values, "\t\t\t%s = &x\n", set)
		} else {
			fmt.Fprintf(values, "\t\t\t%s = x\n", set)
		}
	}
}

// tells is a field every entry of t carries, being required, at a key kind never
// declares: what an entry is when two declarations share its map.
func (w *wireTypes) tells(t, kind *typeDef) []string {
	theirs := map[string]bool{}
	for _, f := range w.fields(kind) {
		if len(f.rel) > 0 {
			theirs[f.rel[0]] = true
		}
	}
	for _, f := range w.fields(t) {
		if f.mem != nil && f.mem.loc != nil && f.mem.loc.Required && len(f.rel) == 1 && !theirs[f.rel[0]] {
			return f.rel
		}
	}
	return nil
}

func (w *wireTypes) hasValue(t *typeDef) bool {
	for _, f := range w.fields(t) {
		if len(f.rel) == 0 {
			return true
		}
	}
	return false
}

func goCamelCase(s string) string {
	lower := func(c byte) bool { return 'a' <= c && c <= 'z' }
	var b []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '_' && i == 0:
			b = append(b, 'X')
		case c == '_' && i+1 < len(s) && lower(s[i+1]):
		case '0' <= c && c <= '9':
			b = append(b, c)
		default:
			if lower(c) {
				c -= 'a' - 'A'
			}
			b = append(b, c)
			for ; i+1 < len(s) && lower(s[i+1]); i++ {
				b = append(b, s[i+1])
			}
		}
	}
	return string(b)
}

func quoted(path []string) string {
	out := make([]string, len(path))
	for i, p := range path {
		out[i] = strconv.Quote(p)
	}
	return strings.Join(out, ", ")
}
