package gen

import (
	"bytes"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
	v2 "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// The readers read the compiled object's messages: each reader type is one message,
// each member one of its fields. Which message and which field is worked out here,
// from the same model both are generated from, and a reader whose member has no
// field, or a field of another shape, stops the generator: a reader that guessed
// would read nothing and say so nowhere.

// typedWire is the wire as the readers see it.
type typedWire struct {
	w  *wireTypes
	of map[*typeDef]*typeDef
}

func newTypedWire(lowered *engine.Node) (*typedWire, error) {
	w, err := buildWire(lowered, v2Wire.Package)
	if err != nil {
		return nil, err
	}
	return &typedWire{w: w, of: map[*typeDef]*typeDef{}}, nil
}

// message is the message a reader type is.
func (x *typedWire) message(t *typeDef) (*typeDef, error) {
	if m, ok := x.of[t]; ok {
		return m, nil
	}
	var m *typeDef
	switch t.role {
	case "kind":
		if k, ok := x.w.kind[t.key]; ok {
			m = k
			break
		}
		// A ROOT GROUP THE READERS CALL A KIND (environments) is the root's entry.
		_, f, ok := x.find(x.w.kind[rootKind], []string{t.key})
		if !ok || f.mem.sub == nil || f.mem.sub.role != "entry" {
			return nil, fmt.Errorf("tcc-gen: no message is the kind %s", t.key)
		}
		m = f.mem.sub
	default:
		if len(t.owners) == 0 {
			return nil, fmt.Errorf("tcc-gen: %s has no owner to find its message through", t.name)
		}
		owner := t.owners[0]
		om, err := x.message(owner)
		if err != nil {
			return nil, err
		}
		key, ok := heldAt(owner, t)
		if !ok {
			return nil, fmt.Errorf("tcc-gen: %s holds %s at no member", owner.name, t.name)
		}
		_, f, ok := x.find(om, key)
		if !ok || f.mem.sub == nil || f.mem.sub.role != t.role {
			return nil, fmt.Errorf("tcc-gen: %s's %s has no message", owner.name, strings.Join(key, "/"))
		}
		m = f.mem.sub
	}
	x.of[t] = m
	return m, nil
}

const rootKind = "root"

// heldAt is the key at which owner holds t.
func heldAt(owner, t *typeDef) ([]string, bool) {
	for _, mem := range owner.members {
		if mem.sub == t {
			return mem.key, true
		}
	}
	return nil, false
}

// find is the field of m at key: one of m's own, or one inside the block field
// outer holds it in.
func (x *typedWire) find(m *typeDef, key []string) (outer *field, inner *field, ok bool) {
	if m == nil {
		return nil, nil, false
	}
	fields := x.w.fields(m)
	for i := range fields {
		if f := fields[i]; f.mem != nil && slices.Equal(f.mem.key, key) {
			return nil, &f, true
		}
	}
	for i := range fields {
		f := fields[i]
		if f.mem == nil || f.mem.sub == nil || f.mem.sub.role != "block" || len(key) == 0 || len(f.mem.key) == 0 || f.mem.key[0] != key[0] {
			continue
		}
		for _, g := range x.w.fields(f.mem.sub) {
			if g.mem != nil && slices.Equal(g.mem.key, key) {
				return &f, &g, true
			}
		}
	}
	return nil, nil, false
}

// findValue is find for a value: a key that is a block's own is the value the
// block holds when it was written as one, a bare `source: path`.
func (x *typedWire) findValue(m *typeDef, key []string) (outer *field, inner *field, ok bool) {
	outer, inner, ok = x.find(m, key)
	if !ok || outer != nil || inner.mem.sub == nil || inner.mem.sub.role != "block" {
		return outer, inner, ok
	}
	for _, g := range x.w.fields(inner.mem.sub) {
		if g.mem != nil && g.mem.loc != nil && slices.Equal(g.mem.key, key) {
			return inner, &g, true
		}
	}
	return outer, inner, ok
}

// fromName is the function reading one message into a reader type.
func fromName(t *typeDef) string { return "from" + t.name }

// convert is a field's value as the reader holds it.
func convert(read, v string) string {
	if read == "Duration" {
		return "time.Duration(" + v + ")"
	}
	if read == "Strings" {
		return "slices.Clone(" + v + ")"
	}
	return v
}

// assign sets dst from the field at (outer, inner) of m, which is not nil.
func (x *typedWire) assign(b *bytes.Buffer, dst string, l Located, outer, inner *field) error {
	if inner.mem.loc == nil {
		return fmt.Errorf("tcc-gen: %s is a value in the reader and a block on the wire", strings.Join(l.Key, "/"))
	}
	if optional(l) != optional(*inner.mem.loc) || protoScalar(l.Read) != protoScalar(inner.mem.loc.Read) {
		return fmt.Errorf("tcc-gen: %s reads as %s and travels as %s", strings.Join(l.Key, "/"), fieldType(l), fieldType(*inner.mem.loc))
	}
	get := "m.Get" + inner.gname + "()"
	if outer != nil {
		get = "m.Get" + outer.gname + "().Get" + inner.gname + "()"
	}
	if !optional(l) {
		fmt.Fprintf(b, "\t%s = %s\n", dst, convert(l.Read, get))
		return nil
	}
	held, guard := "m."+inner.gname, "m."+inner.gname+" != nil"
	if outer != nil {
		fmt.Fprintf(b, "\tif o := m.Get%s(); o != nil && o.%s != nil {\n", outer.gname, inner.gname)
		held = "o." + inner.gname
	} else {
		fmt.Fprintf(b, "\tif %s {\n", guard)
	}
	fmt.Fprintf(b, "\t\tv := %s\n\t\t%s = &v\n\t}\n", convert(l.Read, "*"+held), dst)
	return nil
}

// sub sets dst, a block or the entries of a group, from the field at (outer, inner).
func (x *typedWire) sub(b *bytes.Buffer, dst string, rt *typeDef, list bool, outer, inner *field) error {
	if inner.mem.sub == nil {
		return fmt.Errorf("tcc-gen: %s is a block in the reader and a value on the wire", rt.name)
	}
	want, err := x.message(rt)
	if err != nil {
		return err
	}
	if want != inner.mem.sub {
		return fmt.Errorf("tcc-gen: %s reads %s and the wire holds %s there", rt.name, want.name, inner.mem.sub.name)
	}
	get := "m.Get" + inner.gname + "()"
	if outer != nil {
		get = "m.Get" + outer.gname + "().Get" + inner.gname + "()"
	}
	switch {
	case rt.role == "block":
		fmt.Fprintf(b, "\t%s = %s(%s)\n", dst, fromName(rt), get)
	case list:
		fmt.Fprintf(b, "\tfor _, e := range %s {\n\t\t%s = append(%s, %s(e))\n\t}\n", get, dst, dst, fromName(rt))
	default:
		fmt.Fprintf(b, "\tif es := %s; len(es) > 0 {\n\t\t%s = make(map[string]%s, len(es))\n\t\tfor k, e := range es {\n\t\t\t%s[k] = %s(e)\n\t\t}\n\t}\n", get, dst, rt.name, dst, fromName(rt))
	}
	return nil
}

// present is whether m carries key, written as an expression.
func (x *typedWire) present(m *typeDef, key []string) (string, error) {
	outer, inner, ok := x.find(m, key)
	if !ok {
		return "", fmt.Errorf("tcc-gen: %s has no field at %s", m.name, strings.Join(key, "/"))
	}
	get := "m.Get" + inner.gname + "()"
	held := "m." + inner.gname
	on := "true"
	if outer != nil {
		get = "m.Get" + outer.gname + "().Get" + inner.gname + "()"
		held = "m.Get" + outer.gname + "()." + inner.gname
		on = "m.Get" + outer.gname + "() != nil"
	}
	switch {
	case inner.mem.sub != nil && inner.mem.sub.role == "block":
		return get + " != nil", nil
	case inner.mem.sub != nil:
		return "len(" + get + ") > 0", nil
	case inner.mem.loc.Read == "Strings":
		return "len(" + get + ") > 0", nil
	case optional(*inner.mem.loc) && outer != nil:
		return "(" + on + " && " + held + " != nil)", nil
	case optional(*inner.mem.loc):
		return held + " != nil", nil
	case !scalarPair(inner.mem.loc.Read):
		return get + ` != ""`, nil
	}
	// A required number or flag has no absence on the wire: the block's own is it.
	return on, nil
}

// renderFrom is the reader of one message: every member from its field.
func (x *typedWire) renderFrom(t *typeDef) ([]byte, error) {
	m, err := x.message(t)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "func %s(m *pb.%s) %s {\n\tvar out %s\n\tif m == nil {\n\t\treturn out\n\t}\n", fromName(t), m.name, t.name, t.name)
	for _, mem := range t.members {
		lookup := x.find
		if mem.loc != nil {
			lookup = x.findValue
		}
		outer, inner, ok := lookup(m, mem.key)
		if !ok {
			return nil, fmt.Errorf("tcc-gen: %s.%s (%s) has no field in %s", t.name, mem.name, strings.Join(mem.key, "/"), m.name)
		}
		dst := "out." + mem.name
		if mem.loc != nil {
			if err := x.assign(&b, dst, *mem.loc, outer, inner); err != nil {
				return nil, fmt.Errorf("%s.%s: %w", t.name, mem.name, err)
			}
			continue
		}
		if err := x.sub(&b, dst, mem.sub, mem.sub.list, outer, inner); err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t.name, mem.name, err)
		}
	}
	if t.hasDeclared {
		var has []string
		for _, k := range t.declared {
			p, err := x.present(m, k)
			if err != nil {
				return nil, err
			}
			has = append(has, p)
		}
		// A FIELD WITH NO ABSENCE IS THE BLOCK'S OWN, and the block is here.
		if slices.Contains(has, "true") {
			has = []string{"true"}
		}
		fmt.Fprintf(&b, "\tout.Declared = %s\n", strings.Join(has, " ||\n\t\t"))
	}
	b.WriteString("\treturn out\n}\n\n")
	return b.Bytes(), nil
}

// renderRead is the exported reader: the resource's message, or for a block, the
// block of whichever owner the resource is.
func (x *typedWire) renderRead(t *typeDef) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "// Read%s decodes one from a resource.\nfunc Read%s(r Resource) %s {\n", t.name, t.name, t.name)
	if t.role != "block" {
		m, err := x.message(t)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "\tm, _ := r.msg.(*pb.%s)\n\treturn %s(m)\n}\n\n", m.name, fromName(t))
		return b.Bytes(), nil
	}
	b.WriteString("\tswitch m := r.msg.(type) {\n")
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
		key, ok := heldAt(owner, t)
		if !ok {
			return nil, fmt.Errorf("tcc-gen: %s holds %s at no member", owner.name, t.name)
		}
		outer, inner, ok := x.find(om, key)
		if !ok || outer != nil {
			return nil, fmt.Errorf("tcc-gen: %s's %s has no field of its own", om.name, strings.Join(key, "/"))
		}
		fmt.Fprintf(&b, "\tcase *pb.%s:\n\t\treturn %s(m.Get%s())\n", om.name, fromName(t), inner.gname)
	}
	fmt.Fprintf(&b, "\t}\n\treturn %s{}\n}\n\n", t.name)
	return b.Bytes(), nil
}

// renderUnion is a union's reader: the fields of whichever kind the resource is.
func (x *typedWire) renderUnion(m *model, name string, at []Located, groups []unionGroup, declared []string) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "// Read%s decodes one from a resource.\nfunc Read%s(r Resource) %s {\n\tvar out %s\n\tswitch m := r.msg.(type) {\n", name, name, name, name)
	entries := map[string]*typeDef{}
	for _, t := range m.order {
		entries[t.name] = t
	}
	for _, t := range m.order {
		if t.role != "kind" {
			continue
		}
		wt, err := x.message(t)
		if err != nil {
			return nil, err
		}
		var body bytes.Buffer
		for _, l := range at {
			outer, inner, ok := x.findValue(wt, l.Key)
			if !ok || inner.mem.loc == nil {
				continue
			}
			if err := x.assign(&body, "out."+goIdent(l.Path()), l, outer, inner); err != nil {
				return nil, fmt.Errorf("%s on %s: %w", name, t.key, err)
			}
		}
		for _, g := range groups {
			outer, inner, ok := x.find(wt, []string{g.key})
			if !ok || inner.mem.sub == nil {
				continue
			}
			if err := x.sub(&body, "out."+goIdent(g.key), entries[g.entry], g.list, outer, inner); err != nil {
				return nil, fmt.Errorf("%s on %s: %w", name, t.key, err)
			}
		}
		if body.Len() == 0 {
			continue
		}
		var has []string
		for _, k := range declared {
			if _, _, ok := x.find(wt, []string{k}); !ok {
				continue
			}
			p, err := x.present(wt, []string{k})
			if err != nil {
				return nil, err
			}
			has = append(has, p)
		}
		if len(has) > 0 {
			fmt.Fprintf(&body, "\tout.Declared = %s\n", strings.Join(has, " || "))
		}
		fmt.Fprintf(&b, "\tcase *pb.%s:\n%s", wt.name, indent(body.String()))
	}
	b.WriteString("\t}\n\treturn out\n}\n\n")
	return b.Bytes(), nil
}

func indent(s string) string {
	lines := strings.SplitAfter(s, "\n")
	var b strings.Builder
	for _, l := range lines {
		if l != "" && l != "\n" {
			b.WriteByte('\t')
		}
		b.WriteString(l)
	}
	return b.String()
}

// renderLookups is what the core reads a project's messages through: the resource
// a scope holds by kind and id, and the access entries a resource carries.
func (x *typedWire) renderLookups() ([]byte, error) {
	var b bytes.Buffer
	var owners []*typeDef
	for _, t := range x.w.order {
		if t.role == "kind" && len(x.w.holds[t]) > 0 {
			owners = append(owners, t)
		}
	}
	sort.Slice(owners, func(i, j int) bool { return owners[i].name < owners[j].name })

	b.WriteString("// childOf is the resource of kind and id a scope holds, or nil.\nfunc childOf(m proto.Message, kind, id string) proto.Message {\n\tswitch m := m.(type) {\n")
	for _, t := range owners {
		fmt.Fprintf(&b, "\tcase *pb.%s:\n\t\tswitch kind {\n", t.name)
		for _, f := range x.w.fields(t) {
			if f.held == "" {
				continue
			}
			fmt.Fprintf(&b, "\t\tcase %q:\n\t\t\tif c, ok := m.Get%s()[id]; ok {\n\t\t\t\treturn c\n\t\t\t}\n", f.held, f.gname)
		}
		b.WriteString("\t\t}\n")
	}
	b.WriteString("\t}\n\treturn nil\n}\n\n")

	// A ROOT GROUP READ AS A KIND is read off the root by name.
	var rooted []*typeDef
	for t, wt := range x.of {
		if t.role == "kind" && wt.role == "entry" {
			rooted = append(rooted, t)
		}
	}
	sort.Slice(rooted, func(i, j int) bool { return rooted[i].name < rooted[j].name })
	for _, t := range rooted {
		_, f, _ := x.find(x.w.kind[rootKind], []string{t.key})
		fmt.Fprintf(&b, "// root%s is every %q entry of the project's root, by name.\nfunc root%s(m *pb.%s) map[string]%s {\n\tes := m.Get%s()\n\tif len(es) == 0 {\n\t\treturn nil\n\t}\n\tout := make(map[string]%s, len(es))\n\tfor k, e := range es {\n\t\tout[k] = %s(e)\n\t}\n\treturn out\n}\n\n",
			t.name, t.key, t.name, x.w.kind[rootKind].name, t.name, f.gname, t.name, fromName(t))
	}

	// THE ACCESS ENTRY'S KEYS COME OFF THE VOCABULARY, at generation: a renamed ops
	// would otherwise read every entry as empty and every workload as reaching
	// nothing, with no error anywhere.
	shape := v2.AccessEntryShape()
	reachers := map[string]*typeDef{}
	var kinds []*typeDef
	for _, t := range x.w.order {
		if t.role == "kind" {
			kinds = append(kinds, t)
		}
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i].name < kinds[j].name })

	b.WriteString("// reachesOf is a resource's access entries of one kind, in no order.\nfunc reachesOf(m proto.Message, kind string) []Reach {\n\tvar out []Reach\n\tswitch m := m.(type) {\n")
	for _, t := range kinds {
		var arms bytes.Buffer
		for _, f := range x.w.fields(t) {
			if f.mem == nil || f.mem.sub == nil || f.mem.sub.role != "entry" || f.mem.sub.list || len(f.mem.key) != 1 {
				continue
			}
			if _, ops, ok := x.find(f.mem.sub, []string{shape.Ops}); !ok || ops.mem.loc == nil {
				continue
			}
			reachers[f.mem.sub.name] = f.mem.sub
			fmt.Fprintf(&arms, "\t\tcase %q:\n\t\t\tfor label, e := range m.Get%s() {\n\t\t\t\tif r, ok := reachOf%s(kind, label, e); ok {\n\t\t\t\t\tout = append(out, r)\n\t\t\t\t}\n\t\t\t}\n", f.mem.key[0], f.gname, f.mem.sub.name)
		}
		if arms.Len() > 0 {
			fmt.Fprintf(&b, "\tcase *pb.%s:\n\t\tswitch kind {\n%s\t\t}\n", t.name, arms.String())
		}
	}
	b.WriteString("\t}\n\treturn out\n}\n\n")

	names := make([]string, 0, len(reachers))
	for n := range reachers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		e := reachers[n]
		fmt.Fprintf(&b, "// reachOf%s is one entry as a grant; one asking for no verb is none.\nfunc reachOf%s(kind, label string, m *pb.%s) (Reach, bool) {\n", n, n, n)
		_, ops, _ := x.find(e, []string{shape.Ops})
		fmt.Fprintf(&b, "\tif len(m.Get%s()) == 0 {\n\t\treturn Reach{}, false\n\t}\n\tr := Reach{Kind: kind, Label: label}\n", ops.gname)
		for _, p := range reachFields() {
			outer, inner, ok := x.findValue(e, p.key)
			if !ok || inner.mem.loc == nil {
				continue
			}
			get := "m.Get" + inner.gname + "()"
			if outer != nil {
				get = "m.Get" + outer.gname + "().Get" + inner.gname + "()"
			}
			fmt.Fprintf(&b, "\tr.%s = %s\n", p.dst, convert(p.read, get))
		}
		b.WriteString("\tslices.Sort(r.Ops)\n\treturn r, true\n}\n\n")
	}
	return b.Bytes(), nil
}

// reachField is one field of an access entry, and where a Reach holds it.
type reachField struct {
	dst  string
	key  []string
	read string
}

// reachFields are an access entry's fields, named by the vocabulary.
func reachFields() []reachField {
	shape := v2.AccessEntryShape()
	split := func(p string) []string { return strings.Split(p, "/") }
	return []reachField{
		{"Ops", split(shape.Ops), "Strings"},
		{"Name", split(shape.Name), "String"},
		{"Namespace", split(shape.Namespace), "String"},
		{"Timeout", split(shape.Timeout), "Duration"},
		{"Path", split(shape.MountPath), "String"},
		{"DeliverPort", split(shape.DeliverPort), "String"},
		{"DeliverPath", split(shape.DeliverPath), "String"},
		{"Tools", split(shape.Tools), "Strings"},
	}
}
