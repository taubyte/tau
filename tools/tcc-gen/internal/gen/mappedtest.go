package gen

import (
	"bytes"
	"fmt"
	"go/format"
	"hash/fnv"
	"sort"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
)

// The mapper's tests are generated beside it, off the same trie: every message's
// document with every field written, mapped and compared to the message it must
// become, and every arm refused once — a key nothing declares, a value of the
// wrong type, and an error from the node beneath it.

// mapperCase is one refusal: of a type's document, with v at path.
type mapperCase struct {
	typ  string
	path []string
	v    string
}

// mapperSample is a field's value in a document, and in the message it maps to.
func mapperSample(owner string, f field) (doc, msg string) {
	h := fnv.New32a()
	h.Write([]byte(owner + "." + f.gname))
	n := h.Sum32()%100000 + 1
	l := *f.mem.loc
	var v, typ string
	switch l.Read {
	case "Strings":
		v = fmt.Sprintf("[]string{%q, %q}", owner+"."+f.gname+".0", owner+"."+f.gname+".1")
		return v, v
	case "Bool":
		v, typ = "true", "bool"
	case "Int", "Duration":
		v, typ = fmt.Sprint(n), "int64"
		doc = "int64(" + v + ")"
	case "Float":
		v, typ = fmt.Sprintf("%d.5", n), "float64"
	default:
		v = fmt.Sprintf("%q", owner+"."+f.gname)
		return v, v
	}
	if doc == "" {
		doc = v
	}
	if _, ptr := scalarRead(l); ptr {
		return doc, fmt.Sprintf("ptr[%s](%s)", typ, v)
	}
	return doc, v
}

// mapperNames are the generated helpers' names for t.
func mapperDoc(t string) string  { return "mappedDoc" + t }
func mapperWant(t string) string { return "mappedWant" + t }

// renderMapperType is t's document and message, and every refusal of it.
func (w *wireTypes) renderMapperType(b *bytes.Buffer, t *typeDef, cases *[]mapperCase) {
	root, value := w.trieOf(t)
	doc, want := w.mapperNode(t, root, nil, cases)
	fmt.Fprintf(b, "func %s() map[string]any {\n\treturn %s\n}\n\n", mapperDoc(t.name), doc)
	fmt.Fprintf(b, "func %s() *pb.%s {\n\treturn &pb.%s{%s}\n}\n\n", mapperWant(t.name), t.name, t.name, strings.Join(want, ", "))
	if value != nil {
		d, m := mapperSample(t.name, *value)
		if strings.HasPrefix(m, "ptr[") {
			m = d
		}
		fmt.Fprintf(b, "func mappedValue%s() (any, *pb.%s) {\n\treturn %s, &pb.%s{%s: %s}\n}\n\n", t.name, t.name, d, t.name, value.gname, m)
	}
}

// mapperNode is one node of t's trie as a document, the message fields it sets,
// and its refusals appended to cases.
func (w *wireTypes) mapperNode(t *typeDef, n *trie, path []string, cases *[]mapperCase) (string, []string) {
	under := func(k string) []string { return append(append([]string{}, path...), k) }
	*cases = append(*cases,
		mapperCase{t.name, under(undeclaredKey), `"x"`},
		mapperCase{t.name, under(undeclaredKey), "map[string]any{}"})

	keys := make([]string, 0, len(n.kids))
	for k := range n.kids {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var doc, msg []string
	for _, k := range keys {
		kid := n.kids[k]
		if kid.f == nil {
			d, m := w.mapperNode(t, kid, under(k), cases)
			doc = append(doc, fmt.Sprintf("%q: %s", k, d))
			msg = append(msg, m...)
			continue
		}
		d, m := w.mapperField(t, *kid.f, under(k), cases)
		doc = append(doc, fmt.Sprintf("%q: %s", k, d))
		msg = append(msg, m...)
	}
	return "map[string]any{" + strings.Join(doc, ", ") + "}", msg
}

const (
	undeclaredKey = "zz_undeclared"
	failing       = `map[string]any{"` + undeclaredKey + `": map[string]any{}}`
)

// mapperField is one field, as arm maps it.
func (w *wireTypes) mapperField(t *typeDef, f field, at []string, cases *[]mapperCase) (string, []string) {
	refuse := func(v string) { *cases = append(*cases, mapperCase{t.name, at, v}) }
	switch {
	case f.shared != nil:
		held := w.kind[f.shared.held].name
		refuse(`map[string]any{"v": "x"}`)
		refuse(fmt.Sprintf(`map[string]any{"e": map[string]any{%q: "x", %q: map[string]any{}}}`, f.by[0], undeclaredKey))
		refuse(`map[string]any{"r": ` + failing + `}`)
		return fmt.Sprintf(`map[string]any{"e": %s(), "r": map[string]any{}}`, mapperDoc(f.mem.sub.name)), []string{
			fmt.Sprintf(`%s: map[string]*pb.%s{"e": %s()}`, f.gname, f.mem.sub.name, mapperWant(f.mem.sub.name)),
			fmt.Sprintf(`%s: map[string]*pb.%s{"r": {}}`, f.shared.gname, held),
		}
	case f.held != "":
		held := w.kind[f.held].name
		refuse(`map[string]any{"v": "x"}`)
		refuse(`map[string]any{"k": ` + failing + `}`)
		return `map[string]any{"k": map[string]any{}}`, []string{fmt.Sprintf(`%s: map[string]*pb.%s{"k": {}}`, f.gname, held)}
	case f.mem.sub != nil && f.mem.sub.role == "entry" && !f.mem.sub.list:
		name := f.mem.sub.name
		refuse(`map[string]any{"v": "x"}`)
		refuse(`map[string]any{"k": ` + failing + `}`)
		return fmt.Sprintf(`map[string]any{"k": %s()}`, mapperDoc(name)), []string{fmt.Sprintf(`%s: map[string]*pb.%s{"k": %s()}`, f.gname, name, mapperWant(name))}
	case f.mem.sub != nil && f.mem.sub.list:
		name := f.mem.sub.name
		refuse("struct{}{}")
		refuse("[]any{1}")
		refuse("[]any{" + failing + "}")
		return fmt.Sprintf(`[]any{%s()}`, mapperDoc(name)), []string{fmt.Sprintf(`%s: []*pb.%s{%s()}`, f.gname, name, mapperWant(name))}
	case f.mem.sub != nil:
		name := f.mem.sub.name
		refuse(failing)
		if w.hasValue(f.mem.sub) {
			refuse("struct{}{}")
		}
		return mapperDoc(name) + "()", []string{fmt.Sprintf("%s: %s()", f.gname, mapperWant(name))}
	}
	refuse("struct{}{}")
	if f.mem.loc.Read == "Strings" {
		refuse("[]any{1}")
	}
	d, m := mapperSample(t.name, f)
	return d, []string{f.gname + ": " + m}
}

// RenderMapperTests emits the mapper's tests.
func RenderMapperTests(root *engine.Node, wire Wire) ([]byte, error) {
	w, err := buildWire(root, wire.Package)
	if err != nil {
		return nil, err
	}
	var helpers, mapped, valued, mappers, refusals bytes.Buffer
	var cases []mapperCase
	for _, t := range w.order {
		w.renderMapperType(&helpers, t, &cases)
		fmt.Fprintf(&mapped, "\t\t{%q, func() (proto.Message, error) { return map%s(mapping.Plain(%s()), \"x\") }, %s()},\n", t.name, t.name, mapperDoc(t.name), mapperWant(t.name))
		fmt.Fprintf(&mappers, "\t%q: func(doc map[string]any) error {\n\t\t_, err := map%s(mapping.Plain(doc), \"x\")\n\t\treturn err\n\t},\n", t.name, t.name)
		if _, value := w.trieOf(t); value != nil {
			fmt.Fprintf(&valued, "\t{\n\t\tv, want := mappedValue%s()\n\t\tgot, err := value%s(v, \"x\")\n\t\trequire.NoError(t, err)\n\t\trequire.True(t, proto.Equal(want, got), %q)\n\t\t_, err = value%s(struct{}{}, \"x\")\n\t\trequire.Error(t, err, %q)\n\t}\n", t.name, t.name, t.name, t.name, t.name)
		}
	}
	for _, c := range cases {
		fmt.Fprintf(&refusals, "\t\t{%q, []string{%s}, %s},\n", c.typ, quoted(c.path), c.v)
	}
	projectField := goFieldName(protoName([]string{interp.ProjectKey}))

	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated by tcc-gen. DO NOT EDIT.\n\npackage %s\n\n", wire.MapperPackage)
	fmt.Fprintf(&b, "import (\n\t\"maps\"\n\t\"testing\"\n\n\t\"github.com/stretchr/testify/require\"\n\t\"google.golang.org/protobuf/proto\"\n\n\tpb %q\n\t\"github.com/taubyte/tau/pkg/tcc/mapping\"\n)\n\n", wire.GoImport)
	b.WriteString(helpers.String())
	b.WriteString("// mappedAt is doc with v at path, the nodes along it copied rather than shared.\nfunc mappedAt(doc map[string]any, v any, path ...string) map[string]any {\n\tout := maps.Clone(doc)\n\tif len(path) == 1 {\n\t\tout[path[0]] = v\n\t\treturn out\n\t}\n\tnext, _ := out[path[0]].(map[string]any)\n\tout[path[0]] = mappedAt(next, v, path[1:]...)\n\treturn out\n}\n\n")
	b.WriteString("var mappedBy = map[string]func(map[string]any) error{\n")
	b.Write(mappers.Bytes())
	b.WriteString("}\n\n")
	b.WriteString("type mappedCase struct {\n\tname string\n\tgot  func() (proto.Message, error)\n\twant proto.Message\n}\n\n")
	b.WriteString("// TestEveryMessageMapsEveryField writes every field of a message's document with\n// a value of its own and maps it.\nfunc TestEveryMessageMapsEveryField(t *testing.T) {\n\tfor _, c := range []mappedCase{\n")
	b.Write(mapped.Bytes())
	b.WriteString("\t} {\n\t\tgot, err := c.got()\n\t\trequire.NoError(t, err, c.name)\n\t\trequire.True(t, proto.Equal(c.want, got), \"%s maps to %v\", c.name, got)\n\t}\n}\n\n")
	b.WriteString("// TestABlockWrittenAsItsOneValueMaps is each block that may be written as its\n// one value, written that way.\nfunc TestABlockWrittenAsItsOneValueMaps(t *testing.T) {\n")
	b.Write(valued.Bytes())
	b.WriteString("}\n\n")
	b.WriteString("type refusedCase struct {\n\ttyp  string\n\tpath []string\n\tv    any\n}\n\n")
	b.WriteString("// TestEveryArmRefusesWhatItCannotMap puts, at each key of each document, a key\n// nothing declares, a value of the wrong type, or a node that is itself refused.\nfunc TestEveryArmRefusesWhatItCannotMap(t *testing.T) {\n\tfor _, c := range []refusedCase{\n")
	b.Write(refusals.Bytes())
	fmt.Fprintf(&b, "\t} {\n\t\tdocs := map[string]func() map[string]any{\n")
	for _, t := range w.order {
		fmt.Fprintf(&b, "\t\t\t%q: %s,\n", t.name, mapperDoc(t.name))
	}
	b.WriteString("\t\t}\n\t\trequire.Error(t, mappedBy[c.typ](mappedAt(docs[c.typ](), c.v, c.path...)), \"%s at %v\", c.typ, c.path)\n\t}\n}\n\n")
	fmt.Fprintf(&b, "// TestACompiledObjectMapsItsProject maps a compiled object holding only its\n// project, and refuses one holding anything else.\nfunc TestACompiledObjectMapsItsProject(t *testing.T) {\n\tgot, err := MapSource(mapping.Plain(map[string]any{%q: %s()}))\n\trequire.NoError(t, err)\n\trequire.True(t, proto.Equal(&pb.%s{%s: %s()}, got))\n\n", interp.ProjectKey, mapperDoc(rootMessage), compiledMessage, projectField, mapperWant(rootMessage))
	fmt.Fprintf(&b, "\tfor _, doc := range []map[string]any{\n\t\t{%q: \"x\"},\n\t\t{%q: map[string]any{}},\n\t\t{%q: %s},\n\t} {\n\t\t_, err := MapSource(mapping.Plain(doc))\n\t\trequire.Error(t, err)\n\t}\n}\n", undeclaredKey, undeclaredKey, interp.ProjectKey, failing)

	out, err := format.Source(b.Bytes())
	if err != nil {
		return nil, fmt.Errorf("tcc-gen: the mapper's tests do not format: %w\n%s", err, b.Bytes())
	}
	return out, nil
}
