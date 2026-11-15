package protocolcache

import (
	"slices"
	"strings"
)

// Depends is what one read's answer is a function of: every key it read and every
// prefix it listed. A change to anything else cannot change the answer, so a cache
// that drops the answer when one of these changes is never stale for longer than
// the change takes to arrive. Keys and prefixes are held as a database's observer
// names them, with no leading "/".
type Depends struct {
	Keys     []string
	Prefixes []string
}

// Read notes a key a read looked up.
func (d *Depends) Read(key string) {
	if key = strings.TrimPrefix(key, "/"); !slices.Contains(d.Keys, key) {
		d.Keys = append(d.Keys, key)
	}
}

// Listed notes a prefix a read listed.
func (d *Depends) Listed(prefix string) {
	if p := strings.TrimPrefix(prefix, "/"); !slices.Contains(d.Prefixes, p) {
		d.Prefixes = append(d.Prefixes, p)
	}
}

// Covers says whether a change to key could change an answer that depends on d.
func (d Depends) Covers(key string) bool {
	key = strings.TrimPrefix(key, "/")
	if slices.Contains(d.Keys, key) {
		return true
	}
	return slices.ContainsFunc(d.Prefixes, func(p string) bool { return strings.HasPrefix(key, p) })
}

// Within says whether everything d depends on is already in held, which is how a
// second read shows that nothing new has to be watched.
func (d Depends) Within(held Depends) bool {
	for _, k := range d.Keys {
		if !held.Covers(k) {
			return false
		}
	}
	for _, p := range d.Prefixes {
		if !slices.Contains(held.Prefixes, p) {
			return false
		}
	}
	return true
}

// union is a and what b adds, sharing neither's slices.
func union(a, b Depends) Depends {
	out := Depends{Keys: slices.Clone(a.Keys), Prefixes: slices.Clone(a.Prefixes)}
	for _, p := range b.Prefixes {
		if !slices.Contains(out.Prefixes, p) {
			out.Prefixes = append(out.Prefixes, p)
		}
	}
	for _, k := range b.Keys {
		if !out.Covers(k) {
			out.Keys = append(out.Keys, k)
		}
	}
	return out
}

// covered is d without the keys its own prefixes already hold: one change, one
// match.
func covered(d Depends) Depends {
	if len(d.Prefixes) == 0 {
		return d
	}
	out := Depends{Prefixes: d.Prefixes}
	for _, k := range d.Keys {
		if !(Depends{Prefixes: d.Prefixes}).Covers(k) {
			out.Keys = append(out.Keys, k)
		}
	}
	return out
}
