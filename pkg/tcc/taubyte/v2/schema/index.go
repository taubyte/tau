package schema

import (
	"fmt"
	"slices"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
)

// The one index footprint: every resource is reached by name, so a node holding
// (scope, kind, name) needs a table rather than a walk.
//
//	byName   projects/<pid>[/<scope>/<nsid>]…/<kind>/<name>/links
//	         -> branches/<encoded-branch>/projects/<pid>[/<scope>/<nsid>]…/<kind>/<rid>
//
// Two more answer what resource a name reaches, the zone's names and the cloud's:
//
//	byHost      hosts/<pid>/<reversed fqdn>/links
//	            -> the resource answering, then the zone injecting it
//	byGenerated generated/<pid>/<label>/links -> the resource answering
//
// They are families of their own rather than under projects/<pid>, where every key
// is a resource's scope, kind and name.
//
// A host's fqdn is written with its labels reversed, "www.example.com" as
// "com.example.www", so the names under a zone are one prefix scan and a key is
// still one segment. The cloud's zone is not known at compile, so a generated name
// is filed under its own label.
//
// The kind is in the key, unlike v1's, so no consumer parses kinds out of values.
// The scope is its ids, so resolving outward drops two segments. The value carries
// no commit: `links` accumulates one entry per publish and the reader picks the
// current one.

// index segments. Written here rather than imported from pkg/specs because those are
// v1's paths, and prefixing them was the only alternative to saying what v2's are.
const (
	projectsSegment  = "projects"
	branchesSegment  = "branches"
	linksSegment     = "links"
	hostsSegment     = "hosts"
	generatedSegment = "generated"
)

// IndexAddress is the fixed words an index key is written between.
type IndexAddress struct{ Projects, Branches, Links, Hosts, Generated string }

// IndexShape is that address, for a consumer that has to decompose a key.
func IndexShape() IndexAddress {
	return IndexAddress{Projects: projectsSegment, Branches: branchesSegment, Links: linksSegment,
		Hosts: hostsSegment, Generated: generatedSegment}
}

// ReverseName is a DNS name with its labels in the other order. It is its own
// inverse, so a consumer reading a host key back calls it too.
func ReverseName(fqdn string) string {
	labels := strings.Split(canonicalName(fqdn), ".")
	slices.Reverse(labels)
	return strings.Join(labels, ".")
}

// scopeSegments turns the interpreter's scope chain into path segments, each
// level announced by its own container kind: what a lowering makes is keyed under
// `workflow/<id>`, not `namespace`.
func scopeSegments(scope interp.ScopeChain) []string {
	var out []string
	for _, level := range scope {
		out = append(out, level.Kind, level.ID)
	}
	return out
}

// A branch is the only free-form segment in these paths and git lets it hold `/`,
// which would split it and make readers matching `branches/([^/]+)/…projects/`
// fail silently. So it is percent-encoded, escaping only `/` and `%`:
//
//	main                 -> main
//	feature/x            -> feature%2Fx
//	release/1.2          -> release%2F1.2
//	fix/100%-coverage    -> fix%2F100%25-coverage
//
// `%` is escaped too, since `a%2Fb` is itself a legal branch. Not url.PathEscape:
// a persisted encoding must be frozen here, and common branches stay legible.

// branchEscape introduces an escape, and is therefore itself escaped.
const branchEscape = '%'

// EncodeBranch turns a branch into one path segment; DecodeBranch is its other
// half.
func EncodeBranch(branch string) string {
	if !strings.ContainsAny(branch, "/%") {
		return branch
	}
	// byte-wise deliberately: only these two ASCII bytes are escaped and every other
	// byte is copied through, so a multi-byte rune survives as the bytes it is made of.
	var out strings.Builder
	out.Grow(len(branch) + 4)
	for i := 0; i < len(branch); i++ {
		switch c := branch[i]; c {
		case '/', branchEscape:
			fmt.Fprintf(&out, "%%%02X", c)
		default:
			out.WriteByte(c)
		}
	}
	return out.String()
}

// DecodeBranch reverses EncodeBranch. It is strict (`%2F` and `%25` only) so no
// second spelling of a branch, like `%6Dain`, can exist.
func DecodeBranch(segment string) (string, error) {
	if !strings.ContainsRune(segment, branchEscape) {
		return segment, nil
	}
	var out strings.Builder
	out.Grow(len(segment))
	for i := 0; i < len(segment); i++ {
		c := segment[i]
		if c != branchEscape {
			out.WriteByte(c)
			continue
		}
		if i+2 >= len(segment) {
			return "", fmt.Errorf("decoding branch %q: %q is a truncated escape", segment, segment[i:])
		}
		switch escape := segment[i : i+3]; escape {
		case "%2F":
			out.WriteByte('/')
		case "%25":
			out.WriteByte(branchEscape)
		default:
			return "", fmt.Errorf("decoding branch %q: %q is not an escape this encoding produces — only %%2F and %%25, uppercase", segment, escape)
		}
		i += 2
	}
	return out.String(), nil
}

// byName: this resource, under what it is called, in the scope it is in.
func byName(ic interp.IndexCtx) ([]interp.IndexEntry, error) {
	if ic.Project == "" {
		return nil, fmt.Errorf("indexing %s/%s: the project has no id", ic.Kind, ic.ID)
	}
	if ic.Name == "" {
		return nil, fmt.Errorf("indexing %s/%s: it has no name", ic.Kind, ic.ID)
	}
	if ic.Branch == "" {
		return nil, fmt.Errorf("indexing %s/%s: the compile names no branch", ic.Kind, ic.Name)
	}

	key := append([]string{projectsSegment, ic.Project}, scopeSegments(ic.Scope)...)
	key = append(key, ic.Kind, ic.Name, linksSegment)

	return []interp.IndexEntry{interp.Link(strings.Join(key, "/"), resourcePath(ic.Branch, ic.Project, ic.Scope, ic.Kind, ic.ID))}, nil
}

// resourcePath is where a resource is filed: what every footprint's links say.
func resourcePath(branch, project string, scope interp.ScopeChain, kind, id string) string {
	value := append([]string{branchesSegment, EncodeBranch(branch), projectsSegment, project}, scopeSegments(scope)...)
	return strings.Join(append(value, kind, id), "/")
}

// byHost: every name this zone injects, to what answers it and to the zone.
func byHost(ic interp.IndexCtx) ([]interp.IndexEntry, error) {
	zone := resourcePath(ic.Branch, ic.Project, ic.Scope, ic.Kind, ic.ID)
	var out []interp.IndexEntry
	for _, r := range ReachableNames(ic.Root.Flat()) {
		if r.Zone != ic.ID || r.Fqdn == "" {
			continue
		}
		scope, ok := ic.Locate(r.Kind, r.ID)
		if !ok {
			return nil, fmt.Errorf("indexing %s/%s: %s/%s, which it injects %s onto, is not in the compiled project", ic.Kind, ic.Name, r.Kind, r.ID, r.Fqdn)
		}
		key := strings.Join([]string{hostsSegment, ic.Project, ReverseName(r.Fqdn), linksSegment}, "/")
		out = append(out,
			interp.Link(key, resourcePath(ic.Branch, ic.Project, scope, r.Kind, r.ID)),
			interp.Link(key, zone))
	}
	return out, nil
}

// byGenerated: the name the cloud generates for a resource that answers on one.
func byGenerated(ic interp.IndexCtx) ([]interp.IndexEntry, error) {
	key := strings.Join([]string{generatedSegment, ic.Project, GeneratedLabel(ic.Name), linksSegment}, "/")
	return []interp.IndexEntry{interp.Link(key, resourcePath(ic.Branch, ic.Project, ic.Scope, ic.Kind, ic.ID))}, nil
}

// attachIndexes gives every kind the by-name footprint. Position is V2Resources'
// declaration order with the scope container last, so bucket order is stated
// rather than map order.
func attachIndexes() {
	for i, g := range V2Resources {
		if len(g.Children) == 0 {
			continue
		}
		footprint := []interp.Indexer{byName}
		switch kind, _ := g.Match.(string); {
		case kind == zoneKind:
			footprint = append(footprint, byHost)
		case engine.AnswersOf(g.Children[0]):
			footprint = append(footprint, byGenerated)
		}
		interp.Indexes(i, footprint...)(g.Children[0])
	}
}
