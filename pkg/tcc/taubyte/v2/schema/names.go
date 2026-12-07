package schema

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
)

// What each resource is reached at, assembled once here: the name the cloud
// generates for every resource that answers, and each name a zone injects onto
// one. The cloud's fqdn is never known; the knowable part is returned and the gap
// named.

// Reachable is one name a resource answers at.
type Reachable struct {
	// ID and Kind are the resource answering. A website's names are answered by the
	// gateway it compiles into, so they are that gateway's.
	ID, Kind string
	// Name is the label within the zone, "" for the apex of a zone the project
	// declares.
	Name string
	// Zone is the id of the zone resource injecting it, empty for the name the
	// cloud generates in its own zone, which no config contains.
	Zone string
	// External says another provider answers for the zone, so the cloud serves the
	// name but does not publish it.
	External bool
	// Fqdn is the name as far as it is knowable: complete in a zone the project
	// declares, and the resource's label alone in the cloud's.
	Fqdn string
	// Generated says the rest is the deployment's place in the cloud, so a consumer
	// shows that rather than presenting a label as a whole name.
	Generated bool
	// Srv is the service label the zone publishes an SRV record under beside an
	// injected name, e.g. "postgres" for _postgres._tcp; empty for none.
	Srv string
}

// ReachableNames is every name a resource of the project answers at, ordered by
// fqdn and then by id.
func ReachableNames(obj map[string]any) []Reachable {
	all := collect(projectOf(obj), "")
	at := locatedOf(all)
	var out []Reachable
	for _, res := range all {
		if !answers(res.kind) {
			continue
		}
		label := GeneratedLabel(res.id)
		out = append(out, Reachable{ID: res.id, Kind: res.kind, Name: label, Fqdn: label, Generated: true})
	}

	for _, zone := range all {
		if zone.kind != zoneKind {
			continue
		}
		apex := strings.ToLower(strings.TrimSuffix(zone.str("fqdn"), "."))
		for _, el := range zone.elements(injectKey) {
			target, ok := injected(el, zone.scope, at)
			if !ok {
				continue
			}
			r := Reachable{ID: target.id, Kind: target.kind, Zone: zone.id, External: zone.str("type") == externalZone, Fqdn: apex, Srv: field(el, "srv")}
			if name := field(el, "name"); name != "@" {
				r.Name = strings.ToLower(name)
				if apex != "" {
					r.Fqdn = r.Name + "." + apex
				}
			}
			out = append(out, r)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Fqdn != out[j].Fqdn {
			return out[i].Fqdn < out[j].Fqdn
		}
		return out[i].ID < out[j].ID
	})
	return out
}

const (
	zoneKind  = "zone"
	injectKey = "inject"
)

// injectTarget is the kind an entry points at, and the path to it.
func injectTarget(el map[string]any) (kind, path string) {
	kind = entryAt(el, "to", "kind")
	return kind, entryAt(el, "to", kind)
}

// injected resolves an entry to the resource answering on its name, the way every
// reference is resolved, from the zone's scope.
func injected(el map[string]any, scope string, at located) (compiled, bool) {
	kind, path := injectTarget(el)
	s, name := RefPath(scope, path)
	return at.answering(kind, s, name)
}

// located is the project's resources where a reference finds them, by kind, scope and
// name, and by id.
type located struct{ at, byID map[string]compiled }

func locatedOf(all []compiled) located {
	p := located{at: map[string]compiled{}, byID: map[string]compiled{}}
	for _, res := range all {
		p.at[res.kind+"\x00"+res.scope+"\x00"+res.name] = res
		p.byID[res.id] = res
	}
	return p
}

// answering is what answers for the resource of kind called name at scope: the
// resource itself when its kind answers, and otherwise what it lowers into that does,
// which the compile holds inside it.
func (p located) answering(kind, scope, name string) (compiled, bool) {
	res, ok := p.at[kind+"\x00"+scope+"\x00"+name]
	if !ok {
		return compiled{}, false
	}
	if answers(kind) {
		return res, true
	}
	inside := strings.TrimPrefix(res.scope+"/"+res.name, "/")
	for _, into := range interp.Produces(engine.KindOf(CompileRoot().Children, kind)) {
		held, _ := res.fields[into].(map[string]any)
		for _, id := range slices.Sorted(maps.Keys(held)) {
			if made, ok := p.byID[id]; ok && made.kind == into && made.scope == inside && answers(into) {
				return made, true
			}
		}
	}
	return compiled{}, false
}

// Injects says a zone at apex injecting the name written as name answers for
// fqdn: "@" is the apex itself, anything else a label under it.
func Injects(apex, name, fqdn string) bool {
	apex, fqdn = canonicalName(apex), canonicalName(fqdn)
	return name == "@" && fqdn == apex || strings.ToLower(name)+"."+apex == fqdn
}

// GeneratedLabelLength is how many hex digits of its id's hash a resource's
// generated label keeps.
const GeneratedLabelLength = 8

// GeneratedLabel is the label a resource answers on in the cloud's zone: the first
// GeneratedLabelLength hex digits of its id's sha256, as a commit is shortened. It
// is unique within a project because the compile refuses two ids sharing one.
func GeneratedLabel(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:GeneratedLabelLength]
}

// answers says whether a kind answers on a name, read off the kind.
func answers(kind string) bool { return engine.AnswersOf(engine.KindOf(V2Resources, kind)) }
