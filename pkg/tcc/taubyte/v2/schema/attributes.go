package schema

import (
	"maps"
	"slices"
	"sync"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

// attributes.go is how a consumer asks what a kind's fields are called, so code
// filing values under compiled keys asserts them instead of copying the
// spelling. A compiled key is Key(...)'s joined form, not an InSection name and
// not the authored Path.

// AttributeNames is every compiled key a resource of this kind may carry,
// sorted. An unknown kind has none rather than being an error: a caller asking
// about a kind that no longer exists wants an empty answer, which is what a
// check over it will then report.
func AttributeNames(kind string) []string {
	out := attributeIndex()[kind]
	return append([]string(nil), out...)
}

// IsAttribute reports whether a kind declares a field at this compiled key.
//
// IT IS THE WHOLE POINT OF THIS FILE. A consumer that files a value under a key
// can assert the key is one the vocabulary declares, and a rename then fails a
// test instead of quietly emptying a map.
func IsAttribute(kind, key string) bool {
	for _, name := range attributeIndex()[kind] {
		if name == key {
			return true
		}
	}
	return false
}

// attributeIndex walks the vocabulary once.
//
// IT WALKS THE SAME SHAPE `perenv_test` DOES — the kind's iter and every group
// nested under it — because a nested group's attributes are the resource's as
// much as the top-level ones are: `queue/retry/interval` is declared inside the
// sync type's block and is a field of a `sync`.
var attributeIndex = sync.OnceValue(func() map[string][]string {
	out := map[string][]string{}
	for kind, iter := range engine.Kinds(V2Resources) {
		seen := map[string]bool{}
		for f := range engine.FieldsOf(iter, nil) {
			if f.Attribute.Name != "" {
				seen[filedUnder(f.In)+f.Path()] = true
			}
		}
		out[kind] = slices.Sorted(maps.Keys(seen))
	}
	return out
})

// filedUnder is the key an entry's fields are filed under. Inside a block a group's
// or a list's entries are `*`, the segment a read computes; at its holder's root a
// group's entries file their fields as the holder's own.
func filedUnder(e *engine.Entries) string {
	if e == nil {
		return ""
	}
	at := filedUnder(e.In)
	for _, block := range e.At {
		at += block + "/"
	}
	if at == "" {
		return ""
	}
	return at + e.Name() + "/*/"
}
