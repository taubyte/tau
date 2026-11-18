package engine

import (
	"fmt"
	"sort"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/object"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
)

func New(schema Schema, options ...yaseer.Option) (Engine, error) {
	return NewWith(schema, nil, options...)
}

// NewWith is New for a project giving its variables values: the closed set each
// may take, which the loader needs since one document carries every value's
// spelling. Which value each holds is ProcessFor's argument, so one parse serves
// several readings. Precedence is the root's (Varying).
func NewWith(schema Schema, values map[string][]string, options ...yaseer.Option) (Engine, error) {
	return NewSharing(schema, values, nil, options...)
}

// NewSharing is NewWith for an engine sharing what it loads with every other engine
// given the same Loads: engines reading one project, with the same values, through
// seers sharing a yaseer.Parsed.
func NewSharing(schema Schema, values map[string][]string, loads *Loads, options ...yaseer.Option) (Engine, error) {
	sr, err := yaseer.New(options...)
	if err != nil {
		return nil, fmt.Errorf("parser failed to created seer with %w", err)
	}

	def := schema.(*schemaDef)
	vars, err := variablesFor(def, values)
	if err != nil {
		return nil, err
	}

	return &instance{
		schema: def,
		seer:   sr,
		vars:   vars,
		loads:  loads,
	}, nil
}

// variablesFor pairs what the vocabulary DECLARES with what this project gives it, and
// refuses the three ways that pairing can be wrong. All three are structural — they are
// about the schema and the options, not about any document — so they are answered once
// here rather than surfacing later as an error against somebody's config.
func variablesFor(def *schemaDef, values map[string][]string) (Vars, error) {
	declared := VariablesOf(def.root)
	known := make(map[string]bool, len(declared))
	for _, name := range declared {
		known[name] = true
	}

	// A VALUE SET FOR A VARIABLE THE VOCABULARY DOES NOT HAVE is a caller naming an axis
	// that does not exist. Silently ignored, it reads as an axis that exists and never
	// applies, which is the harder bug of the two.
	for _, name := range sorted(values) {
		if !known[name] {
			return nil, fmt.Errorf("engine: values given for %q, which this schema does not declare as a variable (it declares %s)", name, listOrNone(declared))
		}
	}

	vars := make(Vars, 0, len(declared))
	for _, name := range declared {
		vars = append(vars, Var{Name: name, Values: append([]string(nil), values[name]...)})
	}

	// AN ATTRIBUTE CANNOT VARY BY WHAT THE ROOT DID NOT DECLARE. The mark and the
	// declaration are written in two places, so this is the join between them.
	byMore, err := def.structural()
	if err != nil {
		return nil, err
	}

	// TWO VARIABLES OF ONE ATTRIBUTE MUST NOT SHARE A VALUE, because `<key>_<value>`
	// would then be two keys spelled the same and the document could not say which it
	// meant. Only where one attribute varies by both: two unrelated axes are free to
	// admit the same word.
	return vars, checkCollision(byMore, vars)
}

func checkVaries(root *Node) error {
	declared := VariablesOf(root)
	known := make(map[string]bool, len(declared))
	for _, name := range declared {
		known[name] = true
	}
	var walk func(*Node) error
	walk = func(n *Node) error {
		if n == nil {
			return nil
		}
		for _, attr := range n.Attributes {
			for _, name := range VariesBy(attr) {
				if !known[name] {
					return fmt.Errorf("engine: attribute %q varies by %q, which the root does not declare (it declares %s)", attr.Name, name, listOrNone(declared))
				}
			}
		}
		for _, child := range n.Children {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root)
}

// variesByMore is every attribute under root that varies by two variables or more, in
// the order a walk meets them: the only ones whose values can collide.
func variesByMore(root *Node) []*Attribute {
	var out []*Attribute
	var walk func(*Node)
	walk = func(n *Node) {
		if n == nil {
			return
		}
		for _, attr := range n.Attributes {
			if len(VariesBy(attr)) >= 2 {
				out = append(out, attr)
			}
		}
		for _, child := range n.Children {
			walk(child)
		}
	}
	walk(root)
	return out
}

func checkCollision(byMore []*Attribute, vars Vars) error {
	for _, attr := range byMore {
		from := map[string]string{}
		for _, name := range VariesBy(attr) {
			for _, value := range vars.Values(name) {
				if other, taken := from[value]; taken {
					return fmt.Errorf("engine: attribute %q varies by both %q and %q, and both admit the value %q — %s_%s would mean two things", attr.Name, other, name, value, attr.Name, value)
				}
				from[value] = name
			}
		}
	}
	return nil
}

func sorted(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func listOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

func (s *instance) Process() (object.Object[object.Refrence], error) {
	return s.ProcessFor(nil)
}

// ProcessFor reads the project UNDER ONE BINDING: every attribute that varies by a bound
// variable takes its `<key>_<value>` spelling where the document writes one. The
// documents are parsed once and read many times, which is the point of it being an
// argument.
func (s *instance) ProcessFor(b Bound) (object.Object[object.Refrence], error) {
	bound, err := s.bind(b)
	if err != nil {
		return nil, err
	}
	return load(s.schema.root, s.seer.Query(), s.walk(bound))
}

// bind drops variables this read says nothing about. A binding for a variable
// with no values is refused: nothing claims its suffix, so strict mode would
// reject the author's own override. An empty value means the bare key.
func (s *instance) bind(b Bound) (Bound, error) {
	if len(b) == 0 {
		return nil, nil
	}
	out := make(Bound, len(b))
	for _, name := range sortedBound(b) {
		value := b[name]
		if value == "" {
			continue
		}
		if !s.vars.Has(name) {
			return nil, fmt.Errorf("engine: read bound %q to %q, but this project declares no values for it — nothing may be written per %s", name, value, name)
		}
		out[name] = value
	}
	return out, nil
}

func sortedBound(b Bound) []string {
	out := make([]string, 0, len(b))
	for k := range b {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *instance) walk(b Bound) walk {
	w := walk{bound: b, vars: s.vars, claims: claimed{}, loads: s.loads}
	if s.loads != nil {
		w.read = spellReading(b, s.vars)
	}
	return w
}
