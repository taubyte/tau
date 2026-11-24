// Package mapping is what a generated mapper reads a compiled object through. A
// compile holds nodes, and a list of entries holds plain maps; Source is either,
// one way.
package mapping

import (
	"errors"
	"fmt"
	"iter"
	"math"
	"strconv"
	"time"

	"github.com/taubyte/tau/pkg/tcc/object"
)

// ErrUndeclared is a key the schema does not declare where it sits.
var ErrUndeclared = errors.New("mapping: the schema declares no such key")

// ErrMistyped is a value not of the type the schema declares for it.
var ErrMistyped = errors.New("mapping: a value is not of its declared type")

// Source is one node of a compiled object: its values by name, and the nodes
// under it by name. A value that is itself a map is a node.
type Source interface {
	Values() iter.Seq2[string, any]
	Objects() iter.Seq2[string, Source]
}

// Object is a compiled object's node as a Source.
func Object(o object.Object[object.Refrence]) Source { return node{o} }

type node struct {
	o object.Object[object.Refrence]
}

func (n node) Values() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {
		for k, v := range n.o.Values() {
			if _, ok := v.(map[string]any); ok {
				continue
			}
			if !yield(k, v) {
				return
			}
		}
	}
}

func (n node) Objects() iter.Seq2[string, Source] {
	return func(yield func(string, Source) bool) {
		for k, c := range n.o.Objects() {
			if !yield(k, node{c}) {
				return
			}
		}
		for k, v := range n.o.Values() {
			if m, ok := v.(map[string]any); ok && !yield(k, plain(m)) {
				return
			}
		}
	}
}

// Plain is a decoded document as a Source: every nested map an object, the rest
// values.
func Plain(m map[string]any) Source { return plain(m) }

type plain map[string]any

func (p plain) Values() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {
		for k, v := range p {
			if _, ok := v.(map[string]any); ok {
				continue
			}
			if !yield(k, v) {
				return
			}
		}
	}
}

func (p plain) Objects() iter.Seq2[string, Source] {
	return func(yield func(string, Source) bool) {
		for k, v := range p {
			if m, ok := v.(map[string]any); ok && !yield(k, plain(m)) {
				return
			}
		}
	}
}

// Undeclared is ErrUndeclared at a path.
func Undeclared(at string) error { return fmt.Errorf("%w: %s", ErrUndeclared, at) }

// Under is the path of key under at.
func Under(at, key string) string { return at + "/" + key }

// Leaf refuses a node holding nodes: one the schema declares as values only.
func Leaf(s Source, at string) error {
	for k := range s.Objects() {
		return Undeclared(Under(at, k))
	}
	return nil
}

// Branch refuses a node holding values: one the schema declares as nodes only.
func Branch(s Source, at string) error {
	for k := range s.Values() {
		return Undeclared(Under(at, k))
	}
	return nil
}

// Carries says s has a value at path, through the nodes before its last key.
func Carries(s Source, path ...string) bool {
	if len(path) == 0 {
		return false
	}
	for _, key := range path[:len(path)-1] {
		var next Source
		for k, c := range s.Objects() {
			if k == key {
				next = c
				break
			}
		}
		if next == nil {
			return false
		}
		s = next
	}
	for k := range s.Values() {
		if k == path[len(path)-1] {
			return true
		}
	}
	return false
}

func mistyped(at, want string, v any) error {
	return fmt.Errorf("%w: %s is %T, not %s", ErrMistyped, at, v, want)
}

// Entries is a list of entries, each a node.
func Entries(v any, at string) ([]Source, error) {
	if l, ok := v.([]map[string]any); ok {
		out := make([]Source, len(l))
		for i, m := range l {
			out[i] = plain(m)
		}
		return out, nil
	}
	l, ok := v.([]any)
	if !ok {
		return nil, mistyped(at, "a list", v)
	}
	out := make([]Source, len(l))
	for i, e := range l {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, mistyped(Under(at, strconv.Itoa(i)), "an entry", e)
		}
		out[i] = plain(m)
	}
	return out, nil
}

// Strings is a list of strings.
func Strings(v any, at string) ([]string, error) {
	switch l := v.(type) {
	case []string:
		return append([]string(nil), l...), nil
	case []any:
		out := make([]string, len(l))
		for i, e := range l {
			s, ok := e.(string)
			if !ok {
				return nil, mistyped(Under(at, strconv.Itoa(i)), "a string", e)
			}
			out[i] = s
		}
		return out, nil
	}
	return nil, mistyped(at, "a list of strings", v)
}

// Text is a string.
func Text(v any, at string) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", mistyped(at, "a string", v)
	}
	return s, nil
}

// Bool is a flag.
func Bool(v any, at string) (bool, error) {
	b, ok := v.(bool)
	if !ok {
		return false, mistyped(at, "a bool", v)
	}
	return b, nil
}

// Int is a whole number, of whichever Go type the compile holds it as.
func Int(v any, at string) (int64, error) {
	switch n := v.(type) {
	case int:
		return int64(n), nil
	case int64:
		return n, nil
	case int32:
		return int64(n), nil
	case time.Duration:
		return int64(n), nil
	case uint64:
		if n <= math.MaxInt64 {
			return int64(n), nil
		}
	case float64:
		if n == math.Trunc(n) && math.Abs(n) < 1<<63 {
			return int64(n), nil
		}
	}
	return 0, mistyped(at, "an integer", v)
}

// Float is a number.
func Float(v any, at string) (float64, error) {
	switch n := v.(type) {
	case float64:
		return n, nil
	case int:
		return float64(n), nil
	case int64:
		return float64(n), nil
	}
	return 0, mistyped(at, "a number", v)
}
