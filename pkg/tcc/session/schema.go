package session

import (
	"slices"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

// FromSchema is the bindings a schema root answers by itself, read off root (what
// engine.Root built): compile-free field checks, completion, generated fields and
// document layout. Compiling and cutting views stay the DSL's to give.
func FromSchema(root *engine.Node) Bindings {
	s := schemaBinding{root: root, doc: engine.RootDocument(root)}
	return Bindings{FieldValidator: s, Completer: s, Layout: s, Generator: s}
}

type schemaBinding struct {
	root *engine.Node
	doc  []*engine.Node
}

// fieldsOf is where group's fields are declared and the group to ask for there: one of
// the root's groups, or the root's own document, which the session addresses as "" or
// by its name.
func (s schemaBinding) fieldsOf(group string) ([]*engine.Node, string) {
	if group == "" || group == engine.LeafOf(s.root) {
		return s.doc, ""
	}
	return s.root.Children, group
}

func (s schemaBinding) ValidateField(group string, field []string, value any) error {
	groups, group := s.fieldsOf(group)
	return engine.ValidateField(groups, group, field, value)
}

func (s schemaBinding) Fields(group string) [][]string {
	return engine.CheckFields(s.fieldsOf(group))
}

func (s schemaBinding) RequiredFields(group string) []RequiredField {
	src := engine.RequiredFields(s.fieldsOf(group))
	out := make([]RequiredField, 0, len(src))
	for _, r := range src {
		rf := RequiredField{
			FieldRef:     FieldRef{Path: r.Path, AnyOf: r.AnyOf},
			WhenIn:       r.WhenIn,
			WhenBranch:   r.WhenBranch,
			WhenBranchAt: r.WhenBranchAt,
			Opened:       r.Opened,
			Switch:       r.Switch,
			In:           r.In,
			List:         r.List,
			Claimed:      r.Claimed,
		}
		if r.When != nil {
			rf.When = &FieldRef{Path: r.When.Path}
		}
		out = append(out, rf)
	}
	return out
}

func (s schemaBinding) Field(group string, field []string) (FieldValues, bool) {
	groups, group := s.fieldsOf(group)
	a, _ := engine.FieldAt(groups, group, field)
	if a == nil {
		return s.keyOf(groups, group, field)
	}
	var fv FieldValues
	if e, ok := engine.EnumOf(a); ok {
		fv.Values = slices.Clone(e)
	}
	spec, ok := engine.RefAt(groups, group, field)
	if !ok {
		return fv, true
	}
	fv.Ref = &Reference{Group: spec.Group}
	if spec.KindFrom != "" {
		fv.Ref.Group, fv.Ref.KindFrom = engine.ReferredKind(groups, group, spec, field)
	}
	return fv, true
}

// keyOf is what a new entry of the group at field may be keyed by: a key naming a
// resource is a name in the resource's own scope.
func (s schemaBinding) keyOf(groups []*engine.Node, group string, field []string) (FieldValues, bool) {
	key, ok := engine.KeyAt(groups, group, field)
	if !ok {
		return FieldValues{}, false
	}
	fv := FieldValues{Key: true}
	if key == nil {
		return fv, true
	}
	if spec, ok := engine.RefOf(key); ok && spec.Group != "" {
		fv.Ref = &Reference{Group: spec.Group, NameFrom: spec.NameFrom}
	}
	return fv, true
}

func (s schemaBinding) GeneratedBy(group string, field []string) string {
	groups, group := s.fieldsOf(group)
	return engine.GeneratedBy(groups, group, field)
}

func (schemaBinding) Generate(kind string, seed ...any) (string, error) {
	return engine.Generate(kind, seed...)
}

func (s schemaBinding) ContainerDoc(group string) string {
	return engine.ContainerDoc(s.root.Children, group)
}

func (s schemaBinding) RootDoc() string { return engine.LeafOf(s.root) }

func (s schemaBinding) Identity() (string, string) { return engine.IdentityOf(s.root) }

// Kinds is every group the root declares an instance's singular for.
func (s schemaBinding) Kinds() []Kind {
	groups := engine.Groups(s.root.Children)
	out := make([]Kind, 0, len(groups))
	for _, g := range groups {
		if g.Singular == "" {
			continue
		}
		out = append(out, Kind{Name: strings.ToLower(g.Singular), Group: g.Group, Container: g.Container})
	}
	return out
}
