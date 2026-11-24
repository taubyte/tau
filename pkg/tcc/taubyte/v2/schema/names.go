package schema

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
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
	root := obj
	if inner, ok := obj["object"].(map[string]any); ok {
		root = inner
	}
	all := collect(root, "")
	at := map[string]compiled{}
	var out []Reachable
	for _, res := range all {
		if !answers(res.kind) {
			continue
		}
		at[res.kind+"\x00"+res.scope+"\x00"+res.name] = res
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

// injectKinds are what a zone's entry may point a name at.
var injectKinds = []string{"gateway", "website", "proxy"}

// injectTarget is the kind and name an entry points at.
func injectTarget(el map[string]any) (kind, name string) {
	kind = entryAt(el, "to", "kind")
	return kind, entryAt(el, "to", kind)
}

// injected resolves an entry to the resource answering on its name, the way every
// name is resolved: in the namespace written, else outward from the zone's own.
// A website answers through the gateway it compiles into, which sits inside it
// under the website's name.
func injected(el map[string]any, scope string, at map[string]compiled) (compiled, bool) {
	kind, name := injectTarget(el)
	ns, _ := valueAt(el, "to", "namespace").(string)
	for _, s := range scopeChain(scope, ns) {
		key := kind + "\x00" + s + "\x00" + name
		if kind == "website" {
			key = "gateway\x00" + strings.TrimPrefix(s+"/"+name, "/") + "\x00" + name
		}
		if res, ok := at[key]; ok {
			return res, true
		}
	}
	return compiled{}, false
}

// InjectionOf is what a zone says about one name it injects: the SRV service it
// publishes beside the name, and whether another provider answers for the zone.
func InjectionOf(zone map[string]any, fqdn string) (srv string, external bool) {
	z := compiled{kind: zoneKind, fields: zone}
	apex := canonicalName(z.str("fqdn"))
	fqdn = canonicalName(fqdn)
	for _, el := range z.elements(injectKey) {
		name := field(el, "name")
		if name == "@" && fqdn == apex || strings.ToLower(name)+"."+apex == fqdn {
			srv = field(el, "srv")
			break
		}
	}
	return srv, z.str("type") == externalZone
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
func answers(kind string) bool {
	for _, g := range V2Resources {
		if name, _ := g.Match.(string); name == kind && len(g.Children) > 0 {
			return engine.AnswersOf(g.Children[0])
		}
	}
	return false
}
