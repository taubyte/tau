package gen

import (
	"bytes"
	"fmt"
	"go/format"
	"hash/fnv"
	"sort"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
	v2 "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// The readers' tests are generated beside them: every message filled, one
// distinct value per field, and read back. A reader that read one field from
// another, or none at all, fails on the field's own name.

// filled is one message with every field a reader reads set, and what the
// reader reads it as.
type filled struct{ pb, read string }

// sample is the value a field of owner carries in a test, as the message holds
// it and as the reader does: distinct per field, so a swapped field shows.
func sample(owner string, f *field, l Located) (pb, read string) {
	h := fnv.New32a()
	h.Write([]byte(owner + "." + f.gname))
	n := h.Sum32()%100000 + 1
	var v, pv, rv string
	switch l.Read {
	case "Strings":
		v = fmt.Sprintf("[]string{%q, %q}", owner+"."+f.gname+".0", owner+"."+f.gname+".1")
		return v, v
	case "Bool":
		v, pv, rv = "true", "bool", "bool"
	case "Int":
		v, pv, rv = fmt.Sprint(n), "int64", "int64"
	case "Float":
		v, pv, rv = fmt.Sprintf("%d.5", n), "float64", "float64"
	case "Duration":
		v, pv, rv = fmt.Sprint(n), "int64", "time.Duration"
	default:
		v, pv, rv = fmt.Sprintf("%q", owner+"."+f.gname), "string", "string"
	}
	if !optional(l) {
		if l.Read == "Duration" {
			return v, "time.Duration(" + v + ")"
		}
		return v, v
	}
	return fmt.Sprintf("ptr[%s](%s)", pv, v), fmt.Sprintf("ptr[%s](%s)", rv, v)
}

// fill is t's message m with every field t reads set.
func (x *typedWire) fill(t, m *typeDef) (filled, error) {
	own := []string{}
	outers := map[string][]string{}
	outerOf := map[string]*field{}
	var outerOrder []string
	var read []string
	set := func(outer *field, kv string) {
		if outer == nil {
			own = append(own, kv)
			return
		}
		if _, ok := outerOf[outer.gname]; !ok {
			outerOf[outer.gname] = outer
			outerOrder = append(outerOrder, outer.gname)
		}
		outers[outer.gname] = append(outers[outer.gname], kv)
	}
	for _, mem := range t.members {
		lookup := x.find
		if mem.loc != nil {
			lookup = x.findValue
		}
		outer, inner, ok := lookup(m, mem.key)
		if !ok {
			return filled{}, fmt.Errorf("tcc-gen: %s.%s has no field in %s", t.name, mem.name, m.name)
		}
		owner := m.name
		if outer != nil {
			owner = outer.mem.sub.name
		}
		if mem.loc != nil {
			pv, rv := sample(owner, inner, *mem.loc)
			set(outer, inner.gname+": "+pv)
			read = append(read, mem.name+": "+rv)
			continue
		}
		sub, err := x.fill(mem.sub, inner.mem.sub)
		if err != nil {
			return filled{}, err
		}
		switch {
		case mem.sub.role == "block":
			set(outer, inner.gname+": "+sub.pb)
			read = append(read, mem.name+": "+sub.read)
		case mem.sub.list:
			set(outer, fmt.Sprintf("%s: []*pb.%s{%s}", inner.gname, inner.mem.sub.name, sub.pb))
			read = append(read, fmt.Sprintf("%s: []%s{%s}", mem.name, mem.sub.name, sub.read))
		default:
			set(outer, fmt.Sprintf("%s: map[string]*pb.%s{\"k\": %s}", inner.gname, inner.mem.sub.name, sub.pb))
			read = append(read, fmt.Sprintf("%s: map[string]%s{\"k\": %s}", mem.name, mem.sub.name, sub.read))
		}
	}
	if t.hasDeclared {
		read = append(read, "Declared: true")
	}
	for _, g := range outerOrder {
		own = append(own, fmt.Sprintf("%s: &pb.%s{%s}", g, outerOf[g].mem.sub.name, strings.Join(outers[g], ", ")))
	}
	return filled{
		pb:   fmt.Sprintf("&pb.%s{%s}", m.name, strings.Join(own, ", ")),
		read: fmt.Sprintf("%s{%s}", t.name, strings.Join(read, ", ")),
	}, nil
}

type unionSpec struct {
	name     string
	at       []Located
	groups   []unionGroup
	declared []string
}

// RenderReaderTests emits the readers' tests.
func RenderReaderTests(pkg string, root []*engine.Node, kinds []string, lowered *engine.Node) ([]byte, error) {
	m := buildModel(root, kinds, reservedNames(pkg))
	x, err := newTypedWire(lowered)
	if err != nil {
		return nil, err
	}
	var unions []unionSpec
	for _, u := range readerUnions {
		spec := unionSpec{name: u.name, at: unionFields(root, kinds, u.keys), groups: m.groupsUnder(u.keys)}
		if u.declared {
			spec.declared = u.keys
		}
		unions = append(unions, spec)
	}

	var cases, zero bytes.Buffer
	for _, t := range m.order {
		fmt.Fprintf(&zero, "\t\t{%q, Read%s(Resource{}), %s{}},\n\t\t{%q, Read%s(Resource{msg: &pb.Strings{}}), %s{}},\n", t.name, t.name, t.name, t.name+" of another", t.name, t.name)
		if t.role != "block" {
			wt, err := x.message(t)
			if err != nil {
				return nil, err
			}
			f, err := x.fill(t, wt)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(&cases, "\t\t{%q, Read%s(Resource{msg: %s}), %s},\n", t.name, t.name, f.pb, f.read)
			continue
		}
		seen := map[string]bool{}
		for _, owner := range t.owners {
			om, err := x.message(owner)
			if err != nil {
				return nil, err
			}
			if seen[om.name] {
				continue
			}
			seen[om.name] = true
			key, _ := heldAt(owner, t)
			_, inner, _ := x.find(om, key)
			f, err := x.fill(t, inner.mem.sub)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(&cases, "\t\t{%q, Read%s(Resource{msg: &pb.%s{%s: %s}}), %s},\n", t.name+" of "+om.name, t.name, om.name, inner.gname, f.pb, f.read)
		}
	}

	entries := map[string]*typeDef{}
	for _, t := range m.order {
		entries[t.name] = t
	}
	for _, u := range unions {
		for _, t := range m.order {
			if t.role != "kind" {
				continue
			}
			wt, err := x.message(t)
			if err != nil {
				return nil, err
			}
			var read []string
			for _, l := range u.at {
				outer, inner, ok := x.findValue(wt, l.Key)
				if !ok || inner.mem.loc == nil {
					continue
				}
				owner := wt.name
				if outer != nil {
					owner = outer.mem.sub.name
				}
				_, rv := sample(owner, inner, l)
				read = append(read, goIdent(l.Path())+": "+rv)
			}
			for _, g := range u.groups {
				_, inner, ok := x.find(wt, []string{g.key})
				if !ok || inner.mem.sub == nil {
					continue
				}
				sub, err := x.fill(entries[g.entry], inner.mem.sub)
				if err != nil {
					return nil, err
				}
				if g.list {
					read = append(read, fmt.Sprintf("%s: []%s{%s}", goIdent(g.key), g.entry, sub.read))
				} else {
					read = append(read, fmt.Sprintf("%s: map[string]%s{\"k\": %s}", goIdent(g.key), g.entry, sub.read))
				}
			}
			if len(read) == 0 {
				continue
			}
			for _, k := range u.declared {
				if _, _, ok := x.find(wt, []string{k}); ok {
					read = append(read, "Declared: true")
					break
				}
			}
			f, err := x.fill(t, wt)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(&cases, "\t\t{%q, Read%s(Resource{msg: %s}), %s{%s}},\n", u.name+" of "+t.name, u.name, f.pb, u.name, strings.Join(read, ", "))
		}
	}

	reaches, err := x.renderReachCases()
	if err != nil {
		return nil, err
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated by tcc-gen. DO NOT EDIT.\n\npackage %s\n\n", pkg)
	b.WriteString("import (\n\t\"testing\"\n\t\"time\"\n\n\t\"github.com/stretchr/testify/require\"\n\n\tpb \"" + v2Wire.GoImport + "\"\n)\n\n")
	b.WriteString("func ptr[T any](v T) *T { return &v }\n\n")
	b.WriteString("type readCase struct {\n\tname      string\n\tgot, want any\n}\n\n")
	b.WriteString("// TestEveryReaderReadsEveryField fills every field of a message with a value of\n// its own and reads it back.\nfunc TestEveryReaderReadsEveryField(t *testing.T) {\n\tfor _, c := range []readCase{\n")
	b.Write(cases.Bytes())
	b.WriteString("\t} {\n\t\trequire.Equal(t, c.want, c.got, c.name)\n\t}\n}\n\n")
	b.WriteString("// TestNothingReadsAsTheZeroValue: no resource, or a resource of another kind.\nfunc TestNothingReadsAsTheZeroValue(t *testing.T) {\n\tfor _, c := range []readCase{\n")
	b.Write(zero.Bytes())
	b.WriteString("\t} {\n\t\trequire.Equal(t, c.want, c.got, c.name)\n\t}\n}\n\n")
	b.WriteString("// TestAnAccessEntryIsAGrantOnlyWithOps reads each kind's access entries: one\n// asking for verbs is a grant with every field it carries, one asking for none is\n// a resource lowered into this one.\nfunc TestAnAccessEntryIsAGrantOnlyWithOps(t *testing.T) {\n\tfor _, c := range []readCase{\n")
	b.Write(reaches)
	b.WriteString("\t} {\n\t\trequire.Equal(t, c.want, c.got, c.name)\n\t}\n}\n")

	out, err := format.Source(b.Bytes())
	if err != nil {
		return nil, fmt.Errorf("tcc-gen: the readers' tests do not format: %w", err)
	}
	return out, nil
}

// renderReachCases is one case per kind and access entry.
func (x *typedWire) renderReachCases() ([]byte, error) {
	var b bytes.Buffer
	var kinds []*typeDef
	for _, t := range x.w.order {
		if t.role == "kind" {
			kinds = append(kinds, t)
		}
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i].name < kinds[j].name })
	for _, t := range kinds {
		for _, f := range x.w.fields(t) {
			e := f.mem
			if e == nil || e.sub == nil || e.sub.role != "entry" || e.sub.list || len(e.key) != 1 {
				continue
			}
			_, ops, ok := x.find(e.sub, []string{v2.AccessEntryShape().Ops})
			if !ok || ops.mem.loc == nil {
				continue
			}
			pbs := []string{ops.gname + `: []string{"b", "a"}`}
			want := []string{fmt.Sprintf("Kind: %q", e.key[0]), `Label: "grant"`, `Ops: []string{"a", "b"}`}
			outers := map[string][]string{}
			for _, p := range reachFields() {
				if p.dst == "Ops" {
					continue
				}
				outer, inner, ok := x.findValue(e.sub, p.key)
				if !ok || inner.mem.loc == nil {
					continue
				}
				owner := e.sub.name
				if outer != nil {
					owner = outer.mem.sub.name
				}
				pv, _ := sample(owner, inner, *inner.mem.loc)
				_, rv := sample(owner, inner, Located{Read: p.read, Required: true})
				if outer != nil {
					k := outer.gname + "\x00" + outer.mem.sub.name
					outers[k] = append(outers[k], inner.gname+": "+pv)
				} else {
					pbs = append(pbs, inner.gname+": "+pv)
				}
				want = append(want, p.dst+": "+rv)
			}
			keys := make([]string, 0, len(outers))
			for k := range outers {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				g, msg, _ := strings.Cut(k, "\x00")
				pbs = append(pbs, fmt.Sprintf("%s: &pb.%s{%s}", g, msg, strings.Join(outers[k], ", ")))
			}
			fmt.Fprintf(&b, "\t\t{%q, Resource{msg: &pb.%s{%s: map[string]*pb.%s{\"grant\": {%s}, \"lowered\": {}}}}.Reaches(%q), []Reach{{%s}}},\n",
				t.name+" "+e.key[0], t.name, f.gname, e.sub.name, strings.Join(pbs, ", "), e.key[0], strings.Join(want, ", "))
		}
	}
	return b.Bytes(), nil
}
