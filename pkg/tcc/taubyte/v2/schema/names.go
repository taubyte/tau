package schema

import (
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
	// ID is the resource answering. A website's names are answered by the gateway
	// it compiles into, so the id is that gateway's.
	ID string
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
	// declares, and the project's own portion in the cloud's.
	Fqdn string
	// Generated says the missing piece is the cloud's fqdn, so a consumer shows that
	// rather than presenting a partial name as a whole one.
	Generated bool
}

// ReachableNames is every name a resource of the project answers at, ordered by
// fqdn and then by id.
func ReachableNames(obj map[string]any) []Reachable {
	root := obj
	if inner, ok := obj["object"].(map[string]any); ok {
		root = inner
	}
	projectID, _ := root["id"].(string)

	all := collect(root, "")
	at := map[string]compiled{}
	var out []Reachable
	for _, res := range all {
		if !answers(res.kind) {
			continue
		}
		at[res.kind+"\x00"+res.scope+"\x00"+res.name] = res
		r := Reachable{ID: res.id, Name: GeneratedLabel(res.name), Generated: true}
		if projectID != "" {
			r.Fqdn = GeneratedHost(r.Name, projectID)
		}
		out = append(out, r)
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
			r := Reachable{ID: target.id, Zone: zone.id, External: zone.str("type") == externalZone, Fqdn: apex}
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

// injectKinds are what a zone's entry may point a name at, in the order an
// entry's `to` is read.
var injectKinds = []string{"gateway", "website", "proxy"}

// injectTarget is the kind and name an entry points at, and how many kinds it
// opened: checkInjects refuses anything but one.
func injectTarget(el map[string]any) (kind, name string, opened int) {
	for _, k := range injectKinds {
		if n, _ := valueAt(el, "to", k).(string); n != "" {
			if opened == 0 {
				kind, name = k, n
			}
			opened++
		}
	}
	return kind, name, opened
}

// injected resolves an entry to the resource answering on its name, the way every
// name is resolved: in the namespace written, else outward from the zone's own.
// A website answers through the gateway it compiles into, which sits inside it
// under the website's name.
func injected(el map[string]any, scope string, at map[string]compiled) (compiled, bool) {
	kind, name, opened := injectTarget(el)
	if opened != 1 {
		return compiled{}, false
	}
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

// GeneratedLabel is the label a resource answers on in the cloud's zone: its name,
// spelled as a DNS label.
func GeneratedLabel(name string) string {
	return strings.ToLower(strings.ReplaceAll(name, "_", "-"))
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
