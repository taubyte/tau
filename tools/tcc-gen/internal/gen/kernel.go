package gen

import (
	"bytes"
	"fmt"
	"go/format"
	"slices"
	"strconv"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

// The kernel: a compiled object checked against what its schema declares, one
// straight-line function per message, generated from the model the messages are. It
// shares nothing with the compiler, which is what makes it a check of the compiler.
//
// Four rules, each from a declaration:
//
//   - present: a required field is there, under the branch and the condition it is
//     required in; a default the compiler writes is there where it applies;
//   - set: a value with a closed set is one of it;
//   - identity: a held resource is keyed by its id, and no id is held twice;
//   - reference: a reference the compile rewrote to an id names a resource of the
//     kind it points into, in this object.
//
// A reference kept as written (ByName) is a name, and an entry filed under what it
// reaches is keyed by a name: neither is an id, and neither is checked as one.

// Kernel rules, as the generated code spells them.
const (
	rulePresent   = "RulePresent"
	ruleSet       = "RuleSet"
	ruleIdentity  = "RuleIdentity"
	ruleReference = "RuleReference"
)

// kernelArm is one check the kernel makes, as its test needs to exercise it.
type kernelArm struct {
	typ  *typeDef
	rule string
	key  []string
	loc  Located
	// gate is the key -> values that make the check apply.
	gate []gateValue
}

// gateValue is one sibling a test sets so a check applies: at key, one of values,
// or anything when values is empty; a block that must exist when within.
type gateValue struct {
	key    []string
	values []string
	within bool
}

type kernelWire struct {
	x *typedWire
	// id and name are the schema's identity: the field a resource's id is authored
	// in, which the compile files it under, and the one its name is.
	id, name string
	arms     []kernelArm
}

func newKernelWire(root *engine.Node, pkg string) (*kernelWire, error) {
	w, err := buildWire(root, pkg)
	if err != nil {
		return nil, err
	}
	id, name := engine.IdentityOf(root)
	return &kernelWire{x: &typedWire{w: w, of: map[*typeDef]*typeDef{}}, id: id, name: name}, nil
}

// checks is every message a check function is generated for: those a resource or an
// entry is. A block's fields are checked by what holds it, so a condition reaching
// past the block reads its sibling where it is.
func (k *kernelWire) checks() []*typeDef {
	var out []*typeDef
	for _, t := range k.x.w.order {
		if t.role != "block" {
			out = append(out, t)
		}
	}
	return out
}

// read is how a check reads the field of t at key: its value and its presence.
func (k *kernelWire) read(t *typeDef, key []string) (get, present string, loc Located, err error) {
	outer, inner, ok := k.x.findValue(t, key)
	if !ok || inner.mem.loc == nil {
		return "", "", Located{}, fmt.Errorf("tcc-gen: %s has no value at %s", t.name, strings.Join(key, "/"))
	}
	get = "m.Get" + inner.gname + "()"
	if outer != nil {
		get = "m.Get" + outer.gname + "().Get" + inner.gname + "()"
	}
	present, err = k.x.present(t, key)
	return get, present, *inner.mem.loc, err
}

// gate is the condition a check of l applies under, as an expression and as the
// siblings a test sets to meet it.
func (k *kernelWire) gate(t *typeDef, l Located, when *Condition) (string, []gateValue, error) {
	var parts []string
	var sets []gateValue
	if len(l.Within) > 0 {
		p, err := k.x.present(t, l.Within)
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, p)
		sets = append(sets, gateValue{key: l.Within, within: true})
	}
	if l.Switch && len(l.Opens) > len(l.Within) {
		p, set, err := k.written(t, l.Opens, l.Key)
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, p)
		sets = append(sets, set)
	}
	if when != nil {
		get, present, sib, err := k.read(t, when.Key)
		if err != nil {
			return "", nil, err
		}
		test := present
		switch {
		case len(when.In) == 0:
		case sib.Read == "String":
			test = oneOf(get, when.In)
		default:
			return "", nil, fmt.Errorf("tcc-gen: %s's condition reads %s, which is not a string", l.Path(), strings.Join(when.Key, "/"))
		}
		// A branch and a condition on one discriminator are often the same test.
		if !slices.Contains(parts, test) {
			parts = append(parts, test)
		}
		sets = append(sets, gateValue{key: when.Key, values: when.In})
	}
	if len(parts) == 0 {
		return "true", nil, nil
	}
	return strings.Join(parts, " && "), sets, nil
}

// written is whether the author wrote the block of t at key: one of its fields that
// no default fills, other than the one at but, is there. A block that also holds
// defaults compiles whether or not anybody wrote it, so its message being there says
// nothing. set is the sibling a test writes to write the block.
func (k *kernelWire) written(t *typeDef, key, but []string) (string, gateValue, error) {
	_, f, ok := k.x.find(t, key)
	if !ok || f.mem.sub == nil || f.mem.sub.role != "block" {
		return "", gateValue{}, fmt.Errorf("tcc-gen: %s has no block at %s", t.name, strings.Join(key, "/"))
	}
	var has []string
	var set *gateValue
	for _, d := range f.mem.sub.declared {
		// a scalar under the block's own key is the form that writes no branch
		if slices.Equal(d, but) || slices.Equal(d, key) {
			continue
		}
		p, err := k.x.present(t, d)
		if err != nil {
			return "", gateValue{}, err
		}
		has = append(has, p)
		if _, inner, ok := k.x.findValue(t, d); set == nil && ok && inner.mem.loc != nil {
			set = &gateValue{key: d}
		}
	}
	if len(has) == 0 || set == nil {
		return "", gateValue{}, fmt.Errorf("tcc-gen: %s's block %s has no field that says it was written", t.name, strings.Join(key, "/"))
	}
	return "(" + strings.Join(has, " || ") + ")", *set, nil
}

func oneOf(v string, set []string) string {
	return "oneOf(" + v + ", " + quoted(set) + ")"
}

// renderCheck is t's check: its own fields and its blocks', then the entries and the
// resources it holds.
func (k *kernelWire) renderCheck(b *bytes.Buffer, t *typeDef) error {
	// A nil entry is one written with nothing in it, so what it lacks is reported.
	fmt.Fprintf(b, "func check%s(k *checker, m *pb.%s) {\n\tif m == nil {\n\t\tm = &pb.%s{}\n\t}\n", t.name, t.name, t.name)
	for _, mem := range t.members {
		switch {
		case mem.loc != nil:
			if err := k.renderField(b, t, *mem.loc); err != nil {
				return err
			}
		case mem.sub.role == "block":
			for _, bm := range mem.sub.members {
				if bm.loc != nil {
					if err := k.renderField(b, t, *bm.loc); err != nil {
						return err
					}
					continue
				}
				if err := k.renderEntries(b, t, bm); err != nil {
					return err
				}
			}
		default:
			if err := k.renderEntries(b, t, mem); err != nil {
				return err
			}
		}
	}
	for _, f := range k.x.w.fields(t) {
		if f.held == "" {
			continue
		}
		fmt.Fprintf(b, "\tif es := m.Get%s(); len(es) > 0 {\n\t\tfor id, e := range es {\n\t\t\tk.in(%q, id)\n\t\t\tcheck%s(k, e)\n\t\t\tk.up(2)\n\t\t}\n\t}\n", f.gname, f.held, k.x.w.kind[f.held].name)
	}
	b.WriteString("}\n\n")
	return nil
}

// renderEntries checks each entry of the group mem, and that a required one holds one.
func (k *kernelWire) renderEntries(b *bytes.Buffer, t *typeDef, mem member) error {
	key, e := mem.key, mem.sub
	outer, inner, ok := k.x.find(t, key)
	if !ok {
		return fmt.Errorf("tcc-gen: %s has no group at %s", t.name, strings.Join(key, "/"))
	}
	get := "m.Get" + inner.gname + "()"
	if outer != nil {
		get = "m.Get" + outer.gname + "().Get" + inner.gname + "()"
	}
	if mem.required {
		fmt.Fprintf(b, "\tif len(%s) == 0 {\n\t\tk.report(RulePresent, %q, \"must hold an entry\")\n\t}\n", get, strings.Join(key, "/"))
	}
	if e.list {
		fmt.Fprintf(b, "\tfor i, e := range %s {\n\t\tk.in(%s, strconv.Itoa(i))\n\t\tcheck%s(k, e)\n\t\tk.up(%d)\n\t}\n", get, quoted(key), e.name, len(key)+1)
		return nil
	}
	// An empty map is most of them, and is not worth starting an iteration over.
	fmt.Fprintf(b, "\tif es := %s; len(es) > 0 {\n\t\tfor key, e := range es {\n\t\t\tk.in(%s, key)\n\t\t\tcheck%s(k, e)\n\t\t\tk.up(%d)\n\t\t}\n\t}\n", get, quoted(key), e.name, len(key)+1)
	return nil
}

// renderField is every check one field has.
func (k *kernelWire) renderField(b *bytes.Buffer, t *typeDef, l Located) error {
	get, present, _, err := k.read(t, l.Key)
	if err != nil {
		return err
	}
	path := strconv.Quote(l.Path())
	required := l.Required || l.RequiredWhen != nil || l.Switch
	// A HELD RESOURCE IS KEYED BY ITS ID, which the compile takes out of its fields:
	// the key is checked where it is collected, and only the root carries its own.
	identity := t.role == "kind" && t.key != rootKind && l.Path() == k.id
	if (required || l.Written) && !identity {
		when, detail := l.RequiredWhen, "is required"
		if !required {
			when, detail = l.DefaultWhen, "has a default the compile writes, and is missing"
		}
		gate, sets, err := k.gate(t, l, when)
		if err != nil {
			return err
		}
		// A number or a flag that cannot be absent from its message is there whenever
		// the message is, so there is nothing to check.
		if present != "true" {
			cond := "!(" + present + ")"
			if gate != "true" {
				cond = gate + " && " + cond
			}
			fmt.Fprintf(b, "\tif %s {\n\t\tk.report(%s, %s, %q)\n\t}\n", cond, rulePresent, path, detail)
			k.arms = append(k.arms, kernelArm{typ: t, rule: rulePresent, key: l.Key, loc: l, gate: sets})
		}
	}
	if len(l.Enum) > 0 {
		if err := k.renderSet(b, l, get, present, path); err != nil {
			return err
		}
		k.arms = append(k.arms, kernelArm{typ: t, rule: ruleSet, key: l.Key, loc: l})
	}
	if l.Ref != nil && !l.Ref.ByName {
		kind := strconv.Quote(l.Ref.Group)
		var sets []gateValue
		if l.Ref.KindFrom != "" {
			from := append(append([]string(nil), l.Within...), strings.Split(l.Ref.KindFrom, "/")...)
			kget, _, _, err := k.read(t, from)
			if err != nil {
				return err
			}
			kind = kget
			sets = append(sets, gateValue{key: from})
		}
		switch l.Read {
		case "String":
			fmt.Fprintf(b, "\tk.ref(%s, %s, %s)\n", path, kind, get)
		case "Strings":
			fmt.Fprintf(b, "\tfor _, v := range %s {\n\t\tk.ref(%s, %s, v)\n\t}\n", get, path, kind)
		default:
			return fmt.Errorf("tcc-gen: %s references %s and is not a string", l.Path(), l.Ref.Group)
		}
		k.arms = append(k.arms, kernelArm{typ: t, rule: ruleReference, key: l.Key, loc: l, gate: sets})
	}
	return nil
}

// renderSet checks a value is one its field may hold.
func (k *kernelWire) renderSet(b *bytes.Buffer, l Located, get, present, path string) error {
	cases := make([]string, len(l.Enum))
	for i, v := range l.Enum {
		cases[i] = strconv.Quote(v)
	}
	detail := strconv.Quote("is not one of " + strings.Join(l.Enum, ", "))
	switch l.Read {
	case "String":
		fmt.Fprintf(b, "\tswitch v := %s; v {\n\tcase \"\", %s:\n\tdefault:\n\t\tk.report(%s, %s, strconv.Quote(v)+\" \"+%s)\n\t}\n", get, strings.Join(cases, ", "), ruleSet, path, detail)
	case "Strings":
		fmt.Fprintf(b, "\tfor _, v := range %s {\n\t\tswitch v {\n\t\tcase %s:\n\t\tdefault:\n\t\t\tk.report(%s, %s, strconv.Quote(v)+\" \"+%s)\n\t\t}\n\t}\n", get, strings.Join(cases, ", "), ruleSet, path, detail)
	case "Int":
		fmt.Fprintf(b, "\tif %s {\n\t\tswitch v := %s; v {\n\t\tcase %s:\n\t\tdefault:\n\t\t\tk.report(%s, %s, strconv.FormatInt(v, 10)+\" \"+%s)\n\t\t}\n\t}\n", present, get, strings.Join(l.Enum, ", "), ruleSet, path, detail)
	default:
		return fmt.Errorf("tcc-gen: %s has a closed set and reads as %s, which the kernel cannot compare", l.Path(), l.Read)
	}
	return nil
}

// renderCollect is the first pass over the resources t holds: every id, once, with
// its kind, and every key that is not its resource's id.
func (k *kernelWire) renderCollect(b *bytes.Buffer, t *typeDef) error {
	fmt.Fprintf(b, "func collect%s(k *checker, m *pb.%s) {\n", t.name, t.name)
	for _, f := range k.x.w.fields(t) {
		if f.held == "" {
			continue
		}
		held := k.x.w.kind[f.held]
		id, err := k.identityField(held, k.id)
		if err != nil {
			return err
		}
		name, err := k.identityField(held, k.name)
		if err != nil {
			return err
		}
		fmt.Fprintf(b, "\tfor key, e := range m.Get%s() {\n\t\tk.in(%q, key)\n\t\tk.hold(%q, key, e.Get%s(), e.Get%s())\n", f.gname, f.held, f.held, id, name)
		if len(k.x.w.holds[held]) > 0 {
			fmt.Fprintf(b, "\t\tcollect%s(k, e)\n", held.name)
		}
		b.WriteString("\t\tk.up(2)\n\t}\n")
	}
	b.WriteString("}\n\n")
	return nil
}

// renderHeldAtRoot is how many resources the root holds itself, which sizes the set of
// ids before it is collected.
func (k *kernelWire) renderHeldAtRoot(b *bytes.Buffer, t *typeDef) {
	var lens []string
	for _, f := range k.x.w.fields(t) {
		if f.held != "" {
			lens = append(lens, "len(m.Get"+f.gname+"())")
		}
	}
	if len(lens) == 0 {
		lens = []string{"0"}
	}
	fmt.Fprintf(b, "func heldAtRoot(m *pb.%s) int {\n\treturn %s\n}\n\n", t.name, strings.Join(lens, " + "))
}

// identityField is the Go field a held kind's message carries key in: its id, or
// its name.
func (k *kernelWire) identityField(t *typeDef, key string) (string, error) {
	for _, f := range k.x.w.fields(t) {
		if f.mem != nil && f.mem.loc != nil && len(f.rel) == 1 && f.rel[0] == key {
			return f.gname, nil
		}
	}
	return "", fmt.Errorf("tcc-gen: %s carries no %s", t.name, key)
}

const kernelCore = `// Violation is one way a compiled object breaks what its schema declares.
type Violation struct {
	Rule   Rule
	At     string
	Detail string
}

func (v Violation) String() string { return string(v.Rule) + ": " + v.At + ": " + v.Detail }

// Rule is a declaration a compiled object is checked against.
type Rule string

// The rules.
const (
	// RulePresent: a required field is there, and a default the compile writes.
	RulePresent Rule = "present"
	// RuleSet: a value with a closed set of values is one of them.
	RuleSet Rule = "set"
	// RuleIdentity: a resource is keyed by its id, and no id is held twice.
	RuleIdentity Rule = "identity"
	// RuleReference: a reference names a resource of its kind, in this object.
	RuleReference Rule = "reference"
)

// ErrIncoherent is a compiled object that breaks what its schema declares.
var ErrIncoherent = errors.New("the compiled object breaks its schema")

// IncoherentError is every violation Check found.
type IncoherentError struct{ Violations []Violation }

func (e *IncoherentError) Error() string {
	lines := make([]string, len(e.Violations))
	for i, v := range e.Violations {
		lines[i] = v.String()
	}
	return ErrIncoherent.Error() + ":\n  " + strings.Join(lines, "\n  ")
}

func (e *IncoherentError) Unwrap() error { return ErrIncoherent }

// Check is every way c breaks what its schema declares, sorted by where.
func Check(c *pb.Compiled) []Violation {
	root := c.GetObject()
	if root == nil {
		return nil
	}
	k := checker{kinds: make(map[string]string, heldAtRoot(root))}
	collectRoot(&k, root)
	k.heldTwice()
	checkRoot(&k, root)
	slices.SortFunc(k.out, func(a, b Violation) int {
		return cmp.Or(cmp.Compare(a.At, b.At), cmp.Compare(a.Rule, b.Rule), cmp.Compare(a.Detail, b.Detail))
	})
	return k.out
}

// Checked is Check as an error: nil for a coherent object, an *IncoherentError
// otherwise.
func Checked(c *pb.Compiled) error {
	if v := Check(c); len(v) > 0 {
		return &IncoherentError{Violations: v}
	}
	return nil
}

type checker struct {
	// kinds is every id the object holds, and the kind holding it.
	kinds map[string]string
	// twice is the kinds holding an id after the first, made only when one does.
	twice map[string][]string
	// at is where the walk is, a segment at a time, joined only to report.
	at  []string
	out []Violation
}

func (k *checker) in(seg ...string) { k.at = append(k.at, seg...) }

func (k *checker) up(n int) { k.at = k.at[:len(k.at)-n] }

// where is key under where the walk is.
func (k *checker) where(key string) string {
	at := strings.Join(k.at, "/")
	switch {
	case key == "":
		return at
	case at == "":
		return key
	}
	return at + "/" + key
}

func (k *checker) report(rule Rule, key, detail string) {
	k.out = append(k.out, Violation{Rule: rule, At: k.where(key), Detail: detail})
}

// hold records the resource of kind filed at key, where the walk is, carrying id and
// name. The compile files a resource under its id and leaves it its name.
func (k *checker) hold(kind, key, id, name string) {
	if key == "" {
		k.report(RuleIdentity, "", "is filed under no id")
	}
	if id != "" && id != key {
		k.report(RuleIdentity, "", "is filed under "+strconv.Quote(key)+" and carries the id "+strconv.Quote(id))
	}
	if name == "" {
		k.report(RuleIdentity, "", "has no name")
	}
	if _, twice := k.kinds[key]; twice {
		if k.twice == nil {
			k.twice = map[string][]string{}
		}
		k.twice[key] = append(k.twice[key], kind)
		return
	}
	k.kinds[key] = kind
}

// heldTwice reports each id held more than once, with every kind holding it: once,
// and the same whichever holder the walk met first.
func (k *checker) heldTwice() {
	for key, more := range k.twice {
		all := append(more, k.kinds[key])
		slices.Sort(all)
		k.report(RuleIdentity, key, "is held "+strconv.Itoa(len(all))+" times, as a "+strings.Join(all, ", a "))
	}
}

// ref checks the reference at key names a resource of kind; an empty one names nothing.
func (k *checker) ref(key, kind, id string) {
	if id == "" {
		return
	}
	held, ok := k.kinds[id]
	switch {
	case !ok:
		k.report(RuleReference, key, strconv.Quote(id)+" names nothing in this object")
	case held != kind:
		k.report(RuleReference, key, strconv.Quote(id)+" is a "+held+", not a "+kind)
	}
}

func oneOf(v string, set ...string) bool { return slices.Contains(set, v) }

`

// RenderKernel is Check: a compiled object against everything its schema declares
// that a compiled object can be checked for.
func RenderKernel(root *engine.Node, wire Wire) ([]byte, error) {
	k, err := newKernelWire(root, wire.Package)
	if err != nil {
		return nil, err
	}
	b, err := k.render(wire)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func (k *kernelWire) render(wire Wire) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated by tcc-gen from the DSL. DO NOT EDIT.\n\npackage %s\n\n", wire.MapperPackage)
	fmt.Fprintf(&b, "import (\n\t\"cmp\"\n\t\"errors\"\n\t\"slices\"\n\t\"strconv\"\n\t\"strings\"\n\n\tpb %q\n)\n\n", wire.GoImport)
	b.WriteString(kernelCore)
	for _, t := range k.x.w.order {
		if t.role == "kind" && t.key == rootKind {
			k.renderHeldAtRoot(&b, t)
		}
	}
	for _, t := range k.x.w.order {
		if t.role == "kind" && (t.key == rootKind || len(k.x.w.holds[t]) > 0) {
			if err := k.renderCollect(&b, t); err != nil {
				return nil, err
			}
		}
	}
	for _, t := range k.checks() {
		if err := k.renderCheck(&b, t); err != nil {
			return nil, err
		}
	}
	out, err := format.Source(b.Bytes())
	if err != nil {
		return nil, fmt.Errorf("tcc-gen: the kernel does not format: %w\n%s", err, b.Bytes())
	}
	return out, nil
}
