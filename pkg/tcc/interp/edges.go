package interp

import (
	"cmp"
	"slices"

	"github.com/taubyte/tau/pkg/tcc/object"
	"github.com/taubyte/tau/pkg/tcc/transform"
)

// ResolvedKey is the record of every reference the compile resolved, beside the
// project like LoweredKey. Read it with ResolvedOf.
const ResolvedKey = "resolved"

// Edge is one reference the compile resolved, from the resource that wrote it to the
// one it names.
type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Kind is the group To is in.
	Kind string `json:"kind"`
	// In is the group or list whose entry wrote it, its keys joined from From, and
	// Entry that entry: its key, or its position in a list. Both are empty when From
	// wrote it itself.
	In    string `json:"in,omitempty"`
	Entry string `json:"entry,omitempty"`
	// Ordered says Entry is a position rather than a key.
	Ordered bool `json:"ordered,omitempty"`
	// Field is the attribute holding it, its keys joined from From or the entry. It is
	// empty when the entry's key is the reference.
	Field string `json:"field,omitempty"`
	// What the reference declared: the relationship runs toward From, traffic goes to
	// To, and the value kept the path it was written as.
	Inbound bool `json:"inbound,omitempty"`
	Serves  bool `json:"serves,omitempty"`
	ByName  bool `json:"by_name,omitempty"`
}

// Resolved is everything one compile resolved.
type Resolved struct {
	Edges []Edge `json:"edges,omitempty"`
}

// ResolvedOf reads the record off a compiled object. An object with none, written by
// hand or by a vocabulary that references nothing, resolved nothing.
func ResolvedOf(flat map[string]any) Resolved {
	rec, ok := flat[ResolvedKey].(map[string]any)
	if !ok {
		return Resolved{}
	}
	var out Resolved
	for _, m := range entriesOf(rec["edges"]) {
		out.Edges = append(out.Edges, Edge{
			From: str(m, "from"), To: str(m, "to"), Kind: str(m, "kind"),
			In: str(m, "in"), Entry: str(m, "entry"), Ordered: flag(m, "ordered"), Field: str(m, "field"),
			Inbound: flag(m, "inbound"), Serves: flag(m, "serves"), ByName: flag(m, "by_name"),
		})
	}
	return out
}

// entriesOf reads a list of maps, typed one way fresh from a compile and another after a
// wire format.
func entriesOf(v any) []map[string]any {
	switch list := v.(type) {
	case []map[string]any:
		return list
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

func flag(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

// edgeLog is what the reference pass resolved, kept until the object has somewhere
// beside it to be written.
type edgeLog struct {
	edges []Edge
}

func (l *edgeLog) add(e Edge) { l.edges = append(l.edges, e) }

// recordResolved writes the log beside the project, sorted: the pass meets resources
// in map order, and two compiles of one project are one artifact. A compile that
// resolved nothing writes no record.
type recordResolved struct {
	log *edgeLog
}

func (r *recordResolved) Process(ct transform.Context[object.Refrence], o object.Object[object.Refrence]) (object.Object[object.Refrence], error) {
	edges := slices.Clone(r.log.edges)
	slices.SortFunc(edges, func(a, b Edge) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.In, b.In), cmp.Compare(a.Entry, b.Entry),
			cmp.Compare(a.Field, b.Field), cmp.Compare(a.To, b.To))
	})
	if len(edges) == 0 {
		return o, nil
	}
	list := make([]any, 0, len(edges))
	for _, e := range edges {
		list = append(list, edgeMap(e))
	}
	rec := object.New[object.Refrence]()
	rec.Set("edges", list)
	if err := o.Child(ResolvedKey).Add(rec); err != nil {
		return nil, err
	}
	return o, nil
}

func edgeMap(e Edge) map[string]any {
	m := map[string]any{"from": e.From, "to": e.To, "kind": e.Kind}
	setIf(m, "in", e.In, e.In != "")
	setIf(m, "entry", e.Entry, e.Entry != "")
	setIf(m, "field", e.Field, e.Field != "")
	setIf(m, "ordered", true, e.Ordered)
	setIf(m, "inbound", true, e.Inbound)
	setIf(m, "serves", true, e.Serves)
	setIf(m, "by_name", true, e.ByName)
	return m
}

// setIf keeps val under key only when it says something.
func setIf[V any](m map[string]any, key string, val V, says bool) {
	if says {
		m[key] = val
	}
}

// resolved keeps the edges both of whose ends are held.
func (p projector) resolved(rec map[string]any) map[string]any {
	out := make(map[string]any, len(rec))
	for key, val := range rec {
		out[key] = val
	}
	if _, ok := rec["edges"]; !ok {
		return out
	}
	kept := []any{}
	for _, m := range entriesOf(rec["edges"]) {
		if !p.dropped[str(m, "from")] && !p.dropped[str(m, "to")] {
			kept = append(kept, m)
		}
	}
	out["edges"] = kept
	return out
}
