package schema

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
)

// Every relationship between two resources, as the compile resolved it: the edges
// interp records, each given its class and verb here. Direction is applied here too:
// a delivered verb runs toward the consumer, an inbound reference toward its declarer.

// Relation is one resolved relationship.
type Relation struct {
	From  string // resource id
	To    string // resource id
	Kind  string // the target's kind
	Verb  string // what to call it
	Class Class
	// By is where it is written, whichever way it runs.
	By Declarer
}

// Declarer is the resource a relation is written in and the field writing it, as
// authored: `["database", "orders"]` for an access entry, `["package"]` for a reference,
// `["routes", "1", "handler"]` for one in a list's second element.
type Declarer struct {
	Resource string
	Field    []string
}

// Class is what kind of relationship it is, which is as far as this goes toward
// presentation: a consumer decides how each one looks.
type Class string

const (
	// Use: one resource acting on another, with a verb it asked for.
	Use Class = "use"
	// Handoff: traffic goes there — a route's handler, a proxy's forward, a channel's
	// serve.
	Handoff Class = "handoff"
	// Policy: a function this resource names to decide something about it.
	Policy Class = "policy"
	// Depends: a dependency that grants nothing — a source, a credential, a
	// dead-letter queue.
	Depends Class = "reference"
)

// Relations is every relationship in a compiled project.
func Relations(obj map[string]any) []Relation {
	declared := declaredRelations(interp.ResolvedOf(obj).Edges, collect(projectOf(obj)))
	out := make([]Relation, len(declared))
	for i, d := range declared {
		out[i] = d.Relation
	}
	return out
}

// declared is a relation with who WROTE it: Relation's direction is the flow's, which an
// inbound verb or reference turns around, and what a resource needs in order to resolve
// is the other question — the declarer needs its target, whichever way work moves.
type declared struct {
	Relation
	turned bool
}

// By is the resource that declared the relation, Of the one it names.
func (d declared) By() string {
	if d.turned {
		return d.To
	}
	return d.From
}

func (d declared) Of() string {
	if d.turned {
		return d.From
	}
	return d.To
}

// declaredRelations maps each edge between two resources: an entry filed under what it
// reaches is one use per verb it asks for, and any other reference is one relation.
func declaredRelations(edges []interp.Edge, all []compiled) []declared {
	byID := make(map[string]compiled, len(all))
	for _, res := range all {
		byID[res.id] = res
	}

	var out []declared
	for _, e := range edges {
		from, ok := byID[e.From]
		if _, to := byID[e.To]; !ok || !to {
			continue
		}
		if e.Field == "" {
			out = append(out, uses(from, e)...)
			continue
		}
		out = append(out, reference(e))
	}

	slices.SortStableFunc(out, func(a, b declared) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), cmp.Compare(a.Verb, b.Verb),
			cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Class, b.Class))
	})
	return out
}

// uses: what a resource asked to do to another, one per verb. An inbound verb is turned
// around: `receive` and `subscribe` bring work to the declarer, and a secret's `get`
// delivers its value to it.
func uses(from compiled, e interp.Edge) []declared {
	entry, _ := valueAt(from.fields, append(strings.Split(e.In, "/"), e.Entry)...).(map[string]any)
	var out []declared
	for _, op := range ops(entry) {
		r := declared{Relation: Relation{From: e.From, To: e.To, Kind: e.Kind, Verb: op, Class: Use, By: declarer(e)}}
		if inbound(e.Kind, op) {
			r.From, r.To, r.turned = e.To, e.From, true
		}
		out = append(out, r)
	}
	return out
}

// inbound reports whether this verb's edge points at the DECLARER. Two ways to say it,
// one question: a delivered verb is pushed by the platform and therefore arrives, and a
// verb marked Arrives travels toward the declarer without anything being pushed — a
// secret's value is fetched by the workload and still moves secret -> workload.
func inbound(kind, op string) bool {
	for _, v := range OpsOf(kind) {
		if v.Name == op {
			return v.Delivered || v.Inbound
		}
	}
	return false
}

// reference: a reference resolved to an id grants nothing; one that keeps its path is a
// function deciding something, or where traffic goes when it serves. Written in an entry,
// it is named by the entry: `#2` for a position in a list, the key for a named one.
func reference(e interp.Edge) declared {
	class, verb := Depends, fieldVerb(e)
	if e.ByName {
		class = Policy
		if e.Serves {
			class, verb = Handoff, "serves"
		}
	}
	if e.In != "" {
		label := e.Entry
		if e.Ordered {
			if i, err := strconv.Atoi(e.Entry); err == nil {
				label = "#" + strconv.Itoa(i+1)
			}
		}
		verb = e.In + " " + label
	}
	r := declared{Relation: Relation{From: e.From, To: e.To, Kind: e.Kind, Verb: verb, Class: class, By: declarer(e)}}
	if e.Inbound {
		r.From, r.To, r.turned = e.To, e.From, true
	}
	return r
}

// declarer is where an edge is written: the entry's group or list, the entry, and the
// field in it, without the segment a reference block keeps its target's name under.
func declarer(e interp.Edge) Declarer {
	var field []string
	if e.In != "" {
		field = append(strings.Split(e.In, "/"), e.Entry)
	}
	if e.Field != "" {
		segs := strings.Split(e.Field, "/")
		if _, name := engine.IdentityOf(kindRootNode()); len(field)+len(segs) > 1 && segs[len(segs)-1] == name {
			segs = segs[:len(segs)-1]
		}
		field = append(field, segs...)
	}
	return Declarer{Resource: e.From, Field: field}
}

// fieldVerb is the field without the segment holding the target's name: a reference is
// a block, so `model` is the model and `memory/embedder/name` the embedder.
func fieldVerb(e interp.Edge) string {
	segs := strings.Split(e.Field, "/")
	if _, name := engine.IdentityOf(kindRootNode()); segs[len(segs)-1] == name {
		segs = segs[:len(segs)-1]
	}
	if len(segs) == 0 {
		return e.Kind
	}
	return strings.Join(segs, " ")
}
