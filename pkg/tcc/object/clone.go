package object

import (
	"regexp"
	"slices"
)

// Clone is the whole tree again, its values included, sharing nothing with o.
func (o *object[T]) Clone() Object[T] { return o.clone() }

func (o *object[T]) clone() *object[T] {
	c := &object[T]{
		children:   make(map[string]*object[T], len(o.children)),
		data:       make(map[string]T, len(o.data)),
		regexCache: make(map[string]*regexp.Regexp),
	}
	for name, v := range o.data {
		c.data[name] = cloneValue(v)
	}
	for name, child := range o.children {
		c.children[name] = child.clone()
	}
	return c
}

func cloneValue[T any](v T) T {
	if c, ok := cloneAny(v).(T); ok {
		return c
	}
	return v
}

// cloneAny copies what a value holds by reference: lists and maps, all the way down.
// A nil one stays nil.
func cloneAny(v any) any {
	switch x := v.(type) {
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneAny(e)
		}
		return out
	case map[string]any:
		if x == nil {
			return x
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = cloneAny(e)
		}
		return out
	case []string:
		return slices.Clone(x)
	case Opaque:
		return Opaque(slices.Clone(x))
	}
	return v
}
