package schema

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/interp"
)

// The cross-resource checks, run by tcc over the compiled object: each needs a
// second resource to answer, which an attribute Validator cannot. What tcc
// cannot know becomes a NextValidation answered by the caller's Resolver.
// Broken cannot work, Check is probably not meant, Note is a fact worth seeing.

type Severity string

const (
	Broken Severity = "broken"
	Check  Severity = "check"
	Note   Severity = "note"
)

type Finding struct {
	Severity Severity
	Kind     string // the resource kind, e.g. "service"
	Name     string
	Scope    string // namespace path, "" at the project root
	Title    string
	Detail   string
	// ID is the compiled resource this finding is about, so a caller holding the
	// compiled object can point back at it directly rather than re-resolving
	// Kind/Name/Scope into an id itself. "" when there genuinely is none to point at —
	// an unresolved reference, or two candidates for one slot with no single winner.
	ID string
}

func (f Finding) String() string {
	where := f.Kind + "/" + f.Name
	if f.Scope != "" {
		where += " in " + f.Scope
	}
	return fmt.Sprintf("%s: %s: %s", f.Severity, where, f.Title)
}

// Resolver answers what tcc cannot see, nil when fine. The stub says yes to
// everything so an unwired check never blocks a compile.
type Resolver interface {
	// ZoneDelegated reports whether this cloud is authoritative for the zone apex.
	ZoneDelegated(fqdn string) error
	// ImagePullable reports whether an image reference can be pulled with the
	// credential named, "" meaning anonymously.
	ImagePullable(image, pullSecret string) error
}

type allGood struct{}

func (allGood) ZoneDelegated(string) error         { return nil }
func (allGood) ImagePullable(string, string) error { return nil }

// StubResolver answers yes to everything it is asked.
func StubResolver() Resolver { return allGood{} }

type compiled struct {
	kind, name, scope string
	// id is the KEY a compiled resource is filed under, which is where its id lives —
	// a compiled resource does not carry it as a field.
	id     string
	fields map[string]any
}

// AuditOption narrows what an audit can know about the compile it is reading.
type AuditOption func(*auditOf)

type auditOf struct {
	environment string
	regions     Regions
	// lowered is what the compile lowered, so what a shell produced is placed with it.
	lowered interp.Lowered
}

func auditOptions(opts []AuditOption) auditOf {
	in := auditOf{regions: WithNoRegions()}
	for _, opt := range opts {
		opt(&in)
	}
	if in.regions == nil {
		in.regions = WithNoRegions()
	}
	return in
}

// projectOf is the project inside a compiled object, or the object when it is one.
func projectOf(obj map[string]any) map[string]any {
	if inner, ok := obj[interp.ProjectKey].(map[string]any); ok {
		return inner
	}
	return obj
}

// AuditIn names the environment the object was compiled for, which the object
// itself no longer says; without it the region checks cannot pick a list.
func AuditIn(environment string) AuditOption {
	return func(a *auditOf) { a.environment = environment }
}

// Audit runs every cross-resource check over a compiled object.
func Audit(obj map[string]any, r Resolver, opts ...AuditOption) []Finding {
	if r == nil {
		r = StubResolver()
	}
	in := auditOptions(opts)
	in.lowered = interp.LoweredOf(obj)
	root := projectOf(obj)

	all := collect(root, "")
	byKind := map[string][]compiled{}
	for _, res := range all {
		byKind[res.kind] = append(byKind[res.kind], res)
	}
	pkgs := packagesByID(byKind)

	var out []Finding
	out = append(out, checkReachable(all, byKind)...)
	out = append(out, checkPortsAreFed(all)...)
	out = append(out, checkDelivery(all, pkgs)...)
	out = append(out, checkVariables(all)...)
	out = append(out, checkPackages(all)...)
	out = append(out, checkWorkloadPackages(all, pkgs)...)
	out = append(out, checkRoutes(all)...)
	out = append(out, checkBusIsGuarded(all, byKind)...)
	out = append(out, checkDelegatedFills(obj, all)...)
	out = append(out, checkMountedSites(all)...)
	names := ReachableNames(obj)
	out = append(out, checkGeneratedLabels(all)...)
	out = append(out, checkInjects(all, byKind, names)...)
	out = append(out, checkCertificates(all, byKind, names)...)
	out = append(out, checkServedPackages(all, pkgs, in.lowered)...)
	out = append(out, checkHostWorlds(all)...)
	out = append(out, checkHandlerPorts(all)...)
	out = append(out, checkPortNames(all)...)
	out = append(out, checkDoors(all, byKind)...)
	out = append(out, checkAccessDuplicates(all)...)
	out = append(out, checkDatabaseOps(all)...)
	out = append(out, checkWorkflows(all)...)
	out = append(out, checkRegions(root, all, in)...)
	out = append(out, checkMeshes(root)...)
	out = append(out, checkReplications(root, all)...)
	// The record of what the compile produced sits BESIDE the project, so it is read
	// from the object rather than from the project inside it.
	out = append(out, checkAuthoredBuiltins(interp.LoweredOf(obj), all)...)
	out = append(out, checkLoweringCollisions(root, interp.LoweredOf(obj), all)...)
	out = append(out, checkLoweredLinks(root, all)...)
	out = append(out, checkExternal(all, r)...)

	sort.SliceStable(out, func(i, j int) bool {
		rank := map[Severity]int{Broken: 0, Check: 1, Note: 2}
		return rank[out[i].Severity] < rank[out[j].Severity]
	})
	return out
}

// ScopeKindNames is every kind whose instances are scopes: namespace, and every
// kind lowering into a container of its own. Exported so a reader resolving
// `<scope-kind>/<id>` segments does not assume `namespace`.
func ScopeKindNames() []string {
	out := make([]string, 0, len(scopeGroups()))
	for kind := range scopeGroups() {
		out = append(out, kind)
	}
	sort.Strings(out)
	return out
}

// scopeGroups is every group whose instances are scopes in the COMPILED shape. A
// lowerable kind joins namespace here without becoming another vocabulary kind.
func scopeGroups() map[string]bool {
	out := map[string]bool{}
	for _, key := range interp.ContainerKeys(kindRootNode()) {
		out[key] = true
	}
	return out
}

// collect walks the compiled object into a flat list, carrying each resource's scope.
// Scopes nest, so this recurses on them rather than assuming depth.
func collect(scope map[string]any, path string) []compiled {
	scopes := scopeGroups()
	groups := compiledGroups()
	var out []compiled
	for group, val := range scope {
		if !groups[group] {
			continue
		}
		instances, ok := val.(map[string]any)
		if !ok {
			continue
		}
		for id, v := range instances {
			res, ok := v.(map[string]any)
			if !ok {
				continue
			}
			// One key, two things: inside a kind that is also a container, a group key holds
			// produced resources and access entries.
			if !interp.HeldResource(kindRootNode(), group, id) {
				continue
			}
			name, _ := res["name"].(string)
			if name == "" {
				continue
			}
			if scopes[group] {
				if isResourceKind(group) {
					out = append(out, compiled{kind: group, name: name, scope: path, id: id, fields: res})
				}
				child := path
				child = strings.TrimPrefix(path+"/"+name, "/")
				out = append(out, collect(res, child)...)
				continue
			}
			out = append(out, compiled{kind: group, name: name, scope: path, id: id, fields: res})
		}
	}
	return out
}

func compiledGroups() map[string]bool {
	out := map[string]bool{}
	for _, group := range KindRoot() {
		key, _ := group.Match.(string)
		if key != "" {
			out[key] = true
		}
	}
	return out
}

func isResourceKind(kind string) bool {
	for _, group := range KindRoot() {
		key, _ := group.Match.(string)
		if key != kind || len(group.Children) == 0 {
			continue
		}
		_, ok := group.Children[0].Meta["resource"].([4]string)
		return ok
	}
	return false
}

// at reads a value nested under a key — a reference is a block, so its id sits at
// <field>/name rather than on the field itself.
func (r compiled) at(segments ...string) string {
	// A caller may hand a joined key — InboundBlocks yields "route/handler" — so the
	// segments are flattened first. A field's identity IS its key joined, so the two
	// spellings have to mean the same walk.
	var flat []string
	for _, seg := range segments {
		flat = append(flat, strings.Split(seg, "/")...)
	}
	s, _ := valueAt(r.fields, flat...).(string)
	return s
}

// valueAt walks one level of an object per segment. An attribute's identity is its key
// joined by "/", so `fieldValue(fields, "memory/embedder/name")` and this are the same
// question asked two ways.
func valueAt(fields map[string]any, segments ...string) any {
	cur := fields
	for _, seg := range segments[:len(segments)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			return nil
		}
		cur = next
	}
	return cur[segments[len(segments)-1]]
}

// fieldValue reads a field by its identity — the key, joined.
func fieldValue(fields map[string]any, field string) any {
	return valueAt(fields, strings.Split(field, "/")...)
}

func (r compiled) str(key string) string {
	s, _ := fieldValue(r.fields, key).(string)
	return s
}

// listAt reads a string list, []string or, through JSON, []any, off any object, because
// a SCOPE is not a compiled resource —
// only a container that is also a kind ends up in the flat list, so the allowance on a
// namespace has to be read off the tree.
func listAt(fields map[string]any, key string) []string {
	switch v := fieldValue(fields, key).(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// handoff is one block where a resource hands traffic on, and what it names: the
// kind its author picked, the name, the namespace and the port.
type handoff struct{ kind, name, ns, port string }

// handoffs is every block of r that hands traffic on, on the resource and on the
// entries of its lists (a gateway's routes), in the order written.
func (r compiled) handoffs() []handoff {
	var out []handoff
	for _, prefix := range inboundBlocks() {
		out = append(out, handoff{r.at(prefix, "kind"), r.at(prefix, "name"), r.at(prefix, "namespace"), r.at(prefix, "port")})
	}
	for _, b := range entryInboundBlocks() {
		if b.on != r.kind {
			continue
		}
		for _, el := range r.elements(b.in) {
			out = append(out, handoff{entryAt(el, b.prefix, "kind"), entryAt(el, b.prefix, "name"), entryAt(el, b.prefix, "namespace"), entryAt(el, b.prefix, "port")})
		}
	}
	return out
}

// elements reads a list of objects — a DefineList group — off the compiled object.
func (r compiled) elements(key string) []map[string]any {
	items, ok := fieldValue(r.fields, key).([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		if m, isMap := it.(map[string]any); isMap {
			out = append(out, m)
		}
	}
	return out
}

// field reads a string off a list element.
func field(el map[string]any, key string) string {
	s, _ := el[key].(string)
	return s
}

func (r compiled) block(key string) map[string]any {
	m, _ := fieldValue(r.fields, key).(map[string]any)
	return m
}

// checkReachable: an ingress names a workload, or something delivers work to it, or
// nothing ever starts it.
func checkReachable(all []compiled, byKind map[string][]compiled) []Finding {
	fronted := map[string]bool{}
	for _, res := range all {
		// The ways something is reached, derived from the references whose kind the
		// author picks rather than listed here — a list is a copy, and a copy goes
		// stale the next time a kind gains an inbound block.
		for _, h := range res.handoffs() {
			if h.kind != "" && h.name != "" {
				fronted[h.kind+"/"+h.name] = true
			}
		}
		// An entry hands traffic on too: a mail or an ssh route's target.
		for _, r := range references() {
			if !r.Serves || r.In == "" || r.On != res.kind {
				continue
			}
			for _, el := range res.elements(r.In) {
				kind := r.Kind
				if r.KindFrom != "" {
					kind, _ = fieldValue(el, r.KindFrom).(string)
				}
				if name, _ := fieldValue(el, r.Field).(string); name != "" && kind != "" {
					fronted[kind+"/"+name] = true
				}
			}
		}
	}

	var out []Finding
	for _, res := range all {
		// A package is reached through what runs it, or a route serving its files; one
		// nothing names is unused, not something answering no one.
		if !ServedByRoute(res.kind) || res.kind == "gateway" || res.kind == "function" || res.kind == "package" {
			continue
		}
		if fronted[res.kind+"/"+res.name] {
			continue
		}
		if consumes(res) {
			out = append(out, Finding{Note, res.kind, res.name, res.scope,
				"nothing fronts it, and nothing needs to",
				"It is started by work arriving rather than by a request. Listed so the absence is a decision you can see rather than one you have to remember.", res.id})
			continue
		}
		out = append(out, Finding{Broken, res.kind, res.name, res.scope,
			"nothing reaches it",
			"No gateway route and no proxy names it, and it consumes nothing. It runs and answers no one.", res.id})
	}
	return out
}

// consumes reports whether work ARRIVES at this resource — a delivered verb on any
// access block it declares. Read off the verb table, so a new delivered verb counts
// without an edit here.
func consumes(res compiled) bool {
	for group, val := range res.fields {
		entries, ok := val.(map[string]any)
		if !ok {
			continue
		}
		for _, e := range entries {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			for _, op := range ops(entry) {
				for _, v := range OpsOf(group) {
					if v.Name == op && v.Delivered {
						return true
					}
				}
			}
		}
	}
	return false
}

func ops(entry map[string]any) []string {
	switch v := entry["ops"].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// checkPortsAreFed: a port nothing targets is dead config that reads as working.
func checkPortsAreFed(all []compiled) []Finding {
	var out []Finding
	for _, res := range all {
		ports := res.block("ports")
		if len(ports) == 0 {
			continue
		}
		used := map[string]bool{}
		for _, probe := range []string{"readiness/http/port", "liveness/http/port"} {
			if p := res.at(probe, "http", "path"); p != "" {
				used[p] = true
			}
		}
		for _, val := range res.fields {
			entries, ok := val.(map[string]any)
			if !ok {
				continue
			}
			for _, e := range entries {
				if entry, ok := e.(map[string]any); ok {
					if p, _ := fieldValue(entry, "deliver/port").(string); p != "" {
						used[p] = true
					}
				}
			}
		}
		for _, other := range all {
			for _, h := range other.handoffs() {
				if h.name == res.name && h.port != "" {
					used[h.port] = true
				}
			}
		}
		for port := range ports {
			if used[port] {
				continue
			}
			out = append(out, Finding{Check, res.kind, res.name, res.scope,
				fmt.Sprintf("port %q is declared and nothing reaches it", port),
				"No ingress names it, no probe polls it and nothing is delivered to it. Either something should target this port by name, or the workload is not listening on what it says it is.", res.id})
		}
	}
	return out
}

// checkDelivery: a container has no host ABI, so an item has to be posted to a port
// it declared. A WASM workload is dispatched and needs none.
func checkDelivery(all []compiled, pkgs map[string]compiled) []Finding {
	var out []Finding
	for _, res := range all {
		if !runsAsContainer(res, pkgs) {
			continue // dispatched, not posted to
		}
		for group, val := range res.fields {
			entries, ok := val.(map[string]any)
			if !ok {
				continue
			}
			for target, e := range entries {
				entry, ok := e.(map[string]any)
				if !ok {
					continue
				}
				delivered := false
				for _, op := range ops(entry) {
					for _, v := range OpsOf(group) {
						if v.Name == op && v.Delivered {
							delivered = true
						}
					}
				}
				if !delivered {
					continue
				}
				if p, _ := fieldValue(entry, "deliver/port").(string); p != "" {
					continue
				}
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("receives from %s/%s and declares no deliver port", group, target),
					"A container has no host ABI, so each item has to be posted to a port it declared. Without deliver.port nothing arrives and the workload idles.", res.id})
			}
		}
	}
	return out
}

// runsAsContainer: whether something must be posted to a port. The tier is the
// type of the package the workload names; an image field is not the test, since
// a Dockerfile-built package has none.
func runsAsContainer(res compiled, pkgs map[string]compiled) bool {
	return tierOf(res, pkgs) == ociPackage
}

// packagesByID is every package, by the id a workload's reference compiles to.
func packagesByID(byKind map[string][]compiled) map[string]compiled {
	out := map[string]compiled{}
	for _, p := range byKind["package"] {
		out[p.id] = p
	}
	return out
}

// tierOf is the tier a workload runs on: its package's type's, or the kind's own
// where it has one tier and names no package. "" when neither says.
func tierOf(res compiled, pkgs map[string]compiled) string {
	if p, ok := pkgs[res.at("package", "name")]; ok {
		return p.str("type")
	}
	if engines := EnginesOf(res.kind); len(engines) == 1 {
		return engines[0]
	}
	return ""
}

// checkVariables: a variable delivered as a file needs a path to be mounted at.
func checkVariables(all []compiled) []Finding {
	var out []Finding
	for _, res := range all {
		for name, v := range res.block("variables") {
			entry, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if as, _ := entry["as"].(string); as == "file" {
				if p, _ := entry["path"].(string); p == "" {
					out = append(out, Finding{Broken, res.kind, res.name, res.scope,
						fmt.Sprintf("variable %q is delivered as a file and names no path", name),
						"A file has to be mounted somewhere the workload can open it.", res.id})
				}
			}
		}
	}
	return out
}

// checkPackages: what a package's type, source and build say has to agree, across
// fields no single switch reaches.
//
//	an image AND a build          the image is finished; nothing the build says would run
//	an image that is not oci      an image is what an oci package is
//	a Dockerfile that is not oci  a Dockerfile makes an image
//	oci with neither              there is no image and no recipe for one
//	steps with no output          the build would leave nothing to take
//	a Dockerfile with an output   its artifact is the image it makes
func checkPackages(all []compiled) []Finding {
	var out []Finding
	broken := func(res compiled, what, why string) {
		out = append(out, Finding{Broken, res.kind, res.name, res.scope, what, why, res.id})
	}
	for _, res := range all {
		if res.kind != "package" {
			continue
		}
		typ, way, from := res.str("type"), res.at("build", "kind"), res.at("source", "kind")
		switch {
		case from == "image" && way != "":
			broken(res, "takes its artifact from an image and also declares a build",
				"The image is already built, so nothing the build says would run. Take one out: name the image, or the build that produces one.")
		case from == "image" && typ != ociPackage:
			broken(res, fmt.Sprintf("names an image and is of type %s", typ),
				"An image is what a package of type oci is. Make it oci, or point source at the code this type is built from.")
		case way == dockerfileBuild && typ != ociPackage:
			broken(res, fmt.Sprintf("is built from a Dockerfile and is of type %s", typ),
				"A Dockerfile makes an image, which is a package of type oci. Build a "+typ+" package with steps.")
		case typ == ociPackage && way == "" && from != "image" && from != "builtin":
			broken(res, "is of type oci and names no image and no build",
				"An oci package is an image: point source at one somebody built, or declare the build that makes it.")
		}
		switch output := res.str("output"); {
		case way == stepsBuild && output == "":
			broken(res, "is built with steps and names no output",
				"Steps leave files behind; output says which of them is the artifact, e.g. \"dist\" or \"target/release/app.wasm\".")
		case way == dockerfileBuild && output != "":
			broken(res, "is built from a Dockerfile and names an output",
				"A Dockerfile build's artifact is the image it makes. Take output out.")
		}
	}
	return out
}

// checkWorkloadPackages: a workload runs on its package's tier, which its kind has
// to be able to run, and a wasm component is entered through a named export.
func checkWorkloadPackages(all []compiled, pkgs map[string]compiled) []Finding {
	var out []Finding
	for _, res := range all {
		p, ok := pkgs[res.at("package", "name")]
		if !ok {
			continue // nothing named, or unresolved: the reference's to refuse
		}
		tier := p.str("type")
		engines := EnginesOf(res.kind)
		if len(engines) == 0 {
			continue // names a package it runs nothing of: a website is its files (checkServedPackages)
		}
		if !slices.Contains(engines, tier) {
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				fmt.Sprintf("runs package %s, which is of type %s", p.name, p.str("type")),
				fmt.Sprintf("A %s runs on %s. Name a package that one of those runs.", res.kind, strings.Join(engines, " or ")), res.id})
			continue
		}
		if tier == wasmPackage && res.at("execution", "call") == "" {
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				fmt.Sprintf("runs the wasm package %s and names no entrypoint", p.name),
				"A component exports many functions and the host calls one. Name it in execution.call.", res.id})
		}
	}
	return out
}

// checkMountedSites: a static site built for / and mounted at /docs answers every page
// with a 404 unless the prefix is stripped, and the config looks entirely correct while
// it does. tcc knows both halves — the route's path and that the handler is a package's
// files — so it is the one that can say.
func checkMountedSites(all []compiled) []Finding {
	var out []Finding
	for _, res := range all {
		for i, route := range res.routes() {
			if entryAt(route, "handler", "kind") != "package" {
				continue
			}
			path := field(route, "path")
			if path == "" || path == "/" {
				continue
			}
			if strip, _ := route["strip_prefix"].(bool); strip {
				continue
			}
			out = append(out, Finding{Check, res.kind, res.name, res.scope,
				fmt.Sprintf("route #%d serves a package's files at %q and does not strip the prefix", i+1, path),
				fmt.Sprintf("The site receives %s/... and was almost certainly built for /, so every page is a file it does not have. Set strip_prefix on that route, or build the site with %s as its base.", path, path), res.id})
		}
	}
	return out
}

// routes is a gateway's routes, in the order they are tried; nothing for any other kind.
func (r compiled) routes() []map[string]any {
	if r.kind != "gateway" {
		return nil
	}
	return r.elements("routes")
}

// checkRoutes: a gateway that routes has routes to try, and a route an earlier one
// always answers first is a route nothing reaches.
func checkRoutes(all []compiled) []Finding {
	var out []Finding
	for _, res := range all {
		if res.kind != "gateway" {
			continue
		}
		routes := res.routes()
		if res.at("routing") == "routes" && len(routes) == 0 {
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				"serves nothing",
				"A gateway lists the routes it serves, or names one router that decides where every request goes.", res.id})
		}
		for i, later := range routes {
			for j, earlier := range routes[:i] {
				if shadows(earlier, later) {
					out = append(out, Finding{Broken, res.kind, res.name, res.scope,
						fmt.Sprintf("route #%d (%s) is never reached", i+1, field(later, "path")),
						fmt.Sprintf("Route #%d (%s) is tried first and matches every request it would. Routes are tried in the order written, so put the narrower one first.", j+1, field(earlier, "path")), res.id})
					break
				}
			}
		}
	}
	return out
}

// shadows reports whether every request later matches, earlier matches too: same
// methods or more, and a path earlier's covers. A regex covers nothing anyone can
// read off it, so it is never said to.
func shadows(earlier, later map[string]any) bool {
	if !methodsCover(listAt(earlier, "methods"), listAt(later, "methods")) {
		return false
	}
	ep, lp := field(earlier, "path"), field(later, "path")
	em, lm := matchOf(earlier), matchOf(later)
	switch {
	case em == "exact":
		return lm == "exact" && ep == lp
	case em != "prefix" || lm == "regex":
		return false
	}
	return pathCovers(ep, lp)
}

func matchOf(route map[string]any) string {
	if m := field(route, "match"); m != "" {
		return m
	}
	return "prefix"
}

// pathCovers is whether a prefix route at prefix matches path, a segment at a time:
// /api covers /api and /api/v1, not /apis.
func pathCovers(prefix, path string) bool {
	if prefix == "/" || prefix == path {
		return true
	}
	return strings.HasPrefix(path, strings.TrimSuffix(prefix, "/")+"/")
}

// methodsCover is whether a route answering these methods answers every one of
// those; none means any.
func methodsCover(these, those []string) bool {
	if len(these) == 0 {
		return true
	}
	if len(those) == 0 {
		return false
	}
	for _, m := range those {
		if !slices.Contains(these, m) {
			return false
		}
	}
	return true
}

// checkCertificates: nothing names a certificate, so its names are the whole of
// what it serves. A name a zone injects onto a gateway, or onto a proxy that
// terminates, is served with the certificate covering it most exactly: exactly one
// has to. A certificate covers only names in the project's zones, which cm proves
// before it orders one; a generated name needs none, the cloud's wildcard covering
// it.
func checkCertificates(all []compiled, byKind map[string][]compiled, names []Reachable) []Finding {
	zones := map[string]string{}
	for _, z := range byKind["zone"] {
		zones[z.id] = canonicalName(z.str("fqdn"))
	}
	byID := map[string]compiled{}
	for _, res := range all {
		byID[res.id] = res
	}
	var out []Finding
	for _, c := range byKind["certificate"] {
		for _, n := range listAt(c.fields, "names") {
			if !inAnyZone(strings.TrimPrefix(canonicalName(n), "*."), zones) {
				out = append(out, Finding{Broken, c.kind, c.name, c.scope,
					fmt.Sprintf("covers %s, which is in no zone of this project", n),
					"The cloud orders a certificate only for names in your zones, once it has proven they are yours. Declare the zone, or remove the name.", c.id})
			}
		}
	}

	for _, p := range byKind["proxy"] {
		service := p.str("service")
		if service == "" {
			service = p.name
		}
		if p.at("tls", "mode") == "starttls" && !slices.Contains(StartTLSServices, service) {
			out = append(out, Finding{Broken, p.kind, p.name, p.scope,
				fmt.Sprintf("upgrades %s with STARTTLS, whose opening a proxy does not speak", service),
				fmt.Sprintf("starttls takes %s. Use terminate for a protocol that starts with TLS.", strings.Join(StartTLSServices, ", ")), p.id})
		}
	}

	for _, r := range names {
		res, ok := byID[r.ID]
		zone, inZone := byID[r.Zone]
		if r.Generated || !ok || !inZone || res.kind == "proxy" && !slices.Contains(terminating, res.at("tls", "mode")) {
			continue
		}
		best := bestCertificates(byKind["certificate"], r.Fqdn)
		switch len(best) {
		case 0:
			out = append(out, Finding{Broken, zone.kind, zone.name, zone.scope,
				fmt.Sprintf("injects %s onto %s %s, and no certificate of the project covers it", r.Fqdn, res.kind, res.name),
				fmt.Sprintf("Add %s, or a wildcard over it, to a certificate's names.", r.Fqdn), zone.id})
		case 1:
		default:
			out = append(out, Finding{Broken, zone.kind, zone.name, zone.scope,
				fmt.Sprintf("injects %s, which certificates %s cover equally", r.Fqdn, strings.Join(best, " and ")),
				"Nothing names which one is served. Remove the name from all but one, or give one the exact name.", zone.id})
		}
	}
	return out
}

// bestCertificates is the names of the certificates covering fqdn most exactly.
func bestCertificates(certs []compiled, fqdn string) []string {
	var best []string
	top := 0
	for _, c := range certs {
		switch k := Coverage(listAt(c.fields, "names"), fqdn); {
		case k > top:
			top, best = k, []string{c.name}
		case k == top && k > 0:
			best = append(best, c.name)
		}
	}
	sort.Strings(best)
	return best
}

// checkGeneratedLabels refuses two resources whose ids hash to one generated
// label. Every resource is checked, not only those answering on a name today, so a
// resource that starts answering never meets a collision the compile let in.
func checkGeneratedLabels(all []compiled) []Finding {
	first := map[string]compiled{}
	var out []Finding
	for _, res := range all {
		if res.id == "" {
			continue
		}
		label := GeneratedLabel(res.id)
		held, ok := first[label]
		if !ok {
			first[label] = res
			continue
		}
		if held.id == res.id {
			continue
		}
		out = append(out, Finding{Broken, res.kind, res.name, res.scope,
			fmt.Sprintf("has an id hashing to the generated label %s, as %s %s's does", label, held.kind, held.name),
			"A generated name is the first " + strconv.Itoa(GeneratedLabelLength) + " hex digits of the id's sha256, so two ids sharing them collide. Give one of them a new id.", res.id})
	}
	return out
}

// checkInjects: what a zone's entries can get wrong that no field refuses alone.
// Each points a name at exactly one resource the project has; a proxy owns its
// address, so a name pointed at one is pointed at nothing else; an external zone
// is answered by another provider, so it carries no answers of this cloud's; and
// no two resources answer on one injected name.
func checkInjects(all []compiled, byKind map[string][]compiled, names []Reachable) []Finding {
	answering := map[string]compiled{}
	for _, res := range all {
		if answers(res.kind) {
			answering[res.kind+"\x00"+res.scope+"\x00"+res.name] = res
		}
	}
	byID := map[string]compiled{}
	for _, res := range all {
		byID[res.id] = res
	}

	var out []Finding
	for _, z := range byKind["zone"] {
		if z.str("type") == externalZone && (len(listAt(z.fields, "records")) > 0 || z.at("resolver", "name") != "") {
			out = append(out, Finding{Broken, z.kind, z.name, z.scope,
				"is external and carries records or a resolver",
				"Another provider answers for an external zone, so nothing here is served. Write them at that provider, or make the zone hosted.", z.id})
		}
		for _, el := range z.elements(injectKey) {
			kind, name := injectTarget(el)
			if srv := field(el, "srv"); srv != "" && kind != "proxy" {
				out = append(out, Finding{Broken, z.kind, z.name, z.scope,
					fmt.Sprintf("publishes _%s._tcp.%s for %s %s", srv, field(el, "name"), kind, name),
					"An SRV record says which port a protocol is on, and only a proxy has a port of its own. Drop srv, or point the entry at a proxy.", z.id})
			}
			if _, ok := injected(el, z.scope, answering); !ok {
				out = append(out, Finding{Broken, z.kind, z.name, z.scope,
					fmt.Sprintf("injects %s onto %s %s, which this project does not have", field(el, "name"), kind, name),
					"Name a resource of the project, in the namespace it lives in.", z.id})
			}
		}
	}

	at := map[string][]Reachable{}
	for _, r := range names {
		at[r.Fqdn] = append(at[r.Fqdn], r)
	}
	fqdns := make([]string, 0, len(at))
	for f := range at {
		fqdns = append(fqdns, f)
	}
	sort.Strings(fqdns)
	for _, f := range fqdns {
		if f == "" {
			continue
		}
		on := at[f]
		var held []string
		seen := map[string]bool{}
		for _, r := range on {
			if seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			res := byID[r.ID]
			held = append(held, res.kind+" "+res.name)
		}
		if len(held) < 2 {
			continue
		}
		if on[0].Generated {
			continue // checkGeneratedLabels names it
		}
		sort.Strings(held)
		zone := byID[on[0].ID]
		for _, r := range on {
			if r.Zone != "" {
				zone = byID[r.Zone]
				break
			}
		}
		out = append(out, Finding{Broken, zone.kind, zone.name, zone.scope,
			fmt.Sprintf("points %s at %s", f, strings.Join(held, " and ")),
			"A name answers for one resource. Point it at one, and give that one the routes; a resource can answer on many names.", zone.id})
	}
	return out
}

// canonicalName is a DNS name as it is compared: lower case, without the root's dot.
func canonicalName(n string) string { return strings.ToLower(strings.TrimSuffix(n, ".")) }

func inAnyZone(name string, zones map[string]string) bool {
	for _, z := range zones {
		if name == z || strings.HasSuffix(name, "."+z) {
			return true
		}
	}
	return false
}

// Coverage is how exactly a certificate's names answer for fqdn: 2 for the same
// name, 1 for a wildcard over its first label, 0 for neither. The most exact
// certificate covering a name is the one served on it.
func Coverage(names []string, fqdn string) int {
	fqdn = canonicalName(fqdn)
	top := 0
	for _, n := range names {
		n = canonicalName(n)
		if n == fqdn {
			return 2
		}
		if rest, ok := strings.CutPrefix(n, "*."); ok {
			if _, parent, found := strings.Cut(fqdn, "."); found && parent == rest {
				top = 1
			}
		}
	}
	return top
}

// checkServedPackages: a gateway serves a package's built files itself, and only an
// assets package is files; any other type is something to run, which a route reaches
// through the workload that runs it. A website is said where it was written; the gateway
// it became would only say it again.
func checkServedPackages(all []compiled, pkgs map[string]compiled, lowered interp.Lowered) []Finding {
	named := map[string]compiled{}
	for _, p := range all {
		if p.kind == "package" {
			named[p.scope+"\x00"+p.name] = p
		}
	}
	var out []Finding
	for _, res := range all {
		if res.kind == "website" {
			if p, ok := pkgs[res.at("package", "name")]; ok && p.str("type") != assetsPackage {
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("serves package %s, which is of type %s", p.name, p.str("type")),
					"A website is the files of an assets package. Name one, or route to the workload that runs this package.", res.id})
			}
			continue
		}
		if lowered.Produced(res.id) {
			continue
		}
		for _, route := range res.routes() {
			if entryAt(route, "handler", "kind") != "package" {
				continue
			}
			p, ok := servedPackage(named, res, route)
			if !ok || p.str("type") == assetsPackage {
				continue // unresolved is the reference's to refuse
			}
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				fmt.Sprintf("serves package %s, which is of type %s", p.name, p.str("type")),
				fmt.Sprintf("A route serves the files of an assets package. A %s package runs: route to the function or service that runs it.", p.str("type")), res.id})
		}
	}
	return out
}

// checkHostWorlds: every USE of a function is a place tcc can see, and the function
// says which world it was built against. Comparing the two is what turns "compiles
// clean, fails on live traffic" into an error at compile.
func checkHostWorlds(all []compiled) []Finding {
	// "scope\x00name" -> declared world and the function's own compiled id.
	world := map[string]hostWorld{}
	for _, res := range all {
		if res.kind != "function" {
			continue
		}
		w := res.str("implements")
		if w == "" {
			w = "handler"
		}
		world[res.scope+"\x00"+res.name] = hostWorld{w, res.id}
	}

	// A use names a function and expects one world of it.
	// own is where the use was written; ns is what it said about where to look.
	type use struct{ name, own, ns, wants, where string }
	var uses []use
	for _, res := range all {
		// AN AUTHORIZER'S WORLD DEPENDS ON WHAT IS ASKING. A kind with Ops()
		// names one that is asked `who: caller` about a workload; a gateway
		// names one that is asked about the REQUEST, because whoever reached
		// the edge is not a workload and has none of a caller's fields.
		authorizerWorld := "authorizer"
		switch res.kind {
		case "gateway":
			authorizerWorld = "http-authorizer"
		case "proxy", "smtp", "ssh":
			authorizerWorld = res.kind + "-authorizer"
		}
		if d, ok := doorsOf()[res.kind]; ok {
			for _, el := range res.elements(d.list) {
				where := fmt.Sprintf("%s/%s %s %q", res.kind, res.name, d.match, field(el, d.match))
				if entryAt(el, "target", "kind") == "function" {
					uses = append(uses, use{entryAt(el, "target", "name"), res.scope, entryAt(el, "target", "namespace"), res.kind + "-handler", where})
				}
			}
		}
		if n := res.at("authorizer", "name"); n != "" {
			uses = append(uses, use{n, res.scope, res.at("authorizer", "namespace"), authorizerWorld, res.kind + "/" + res.name + " authorizer"})
		}
		if n := res.at("transformer", "name"); n != "" && res.kind == "gateway" {
			uses = append(uses, use{n, res.scope, res.at("transformer", "namespace"), "gateway-transformer", res.kind + "/" + res.name + " transformer"})
		}
		// A ROUTER ANSWERS WITH A DESTINATION, not a response, so it is built against
		// its own world — and a gateway's is not a proxy's: one is handed a parsed
		// request, the other bytes on a connection.
		if n := res.at("router", "name"); n != "" {
			w := ""
			switch res.kind {
			case "gateway":
				w = "gateway-router"
			case "proxy":
				w = "proxy-router"
			}
			if w != "" {
				uses = append(uses, use{n, res.scope, res.at("router", "namespace"), w, res.kind + "/" + res.name + " router"})
			}
		}
		for i, route := range res.routes() {
			where := fmt.Sprintf("%s/%s route #%d", res.kind, res.name, i+1)
			if entryAt(route, "handler", "kind") == "function" {
				uses = append(uses, use{entryAt(route, "handler", "name"), res.scope, entryAt(route, "handler", "namespace"), "handler", where})
			}
		}
		// An admission validator: instances/validator/name is its only use site, and its
		// world is the same whatever holds the instances.
		if n := res.at("instances", "validator", "name"); n != "" {
			uses = append(uses, use{n, res.scope, res.at("instances", "validator", "namespace"), "instance-validator", res.kind + "/" + res.name + " instances validator"})
		}
	}

	var out []Finding
	for _, u := range uses {
		found, known := lookupWorld(world, u.name, u.own, u.ns)
		if !known {
			// A name resolving to nothing compiles clean as an empty field, so it is
			// reported here: the transformer, router or authorizer would never run.
			out = append(out, Finding{Broken, "function", u.name, u.ns,
				fmt.Sprintf("is named as a %s by %s, and does not exist", u.wants, u.where),
				"The name is the key of the entry, and a key is not a reference the compiler resolves — so this one names nothing and the step never runs.", ""})
			continue
		}
		if found.w == u.wants {
			continue
		}
		out = append(out, Finding{Broken, "function", u.name, u.ns,
			fmt.Sprintf("is used as a %s by %s, and implements %s", u.wants, u.where, found.w),
			"Those are different host interfaces. The function will be handed a world it was not built to read, which compiles clean and fails on live traffic.", found.id})
	}
	return out
}

// servedPackage is the package a route's handler names, resolved by name the way a route
// is: in the namespace it says, else outward from the gateway's own scope.
func servedPackage(named map[string]compiled, gateway compiled, route map[string]any) (compiled, bool) {
	name := entryAt(route, "handler", "name")
	for _, scope := range scopeChain(gateway.scope, entryAt(route, "handler", "namespace")) {
		if p, ok := named[scope+"\x00"+name]; ok {
			return p, true
		}
	}
	return compiled{}, false
}

// hostWorld is a function's declared world and its own compiled id.
type hostWorld struct{ w, id string }

// lookupWorld resolves a named function the way every name is resolved.
func lookupWorld(world map[string]hostWorld, name, own, ns string) (hostWorld, bool) {
	for _, scope := range scopeChain(own, ns) {
		if w, ok := world[scope+"\x00"+name]; ok {
			return w, true
		}
	}
	return hostWorld{}, false
}

// checkWorkflows: what only a workflow can get wrong. A step naming a function that
// does not exist is NOT here — that one is a link in the lowering, and checkLoweredLinks
// reports it generically, with the trail.
func checkWorkflows(all []compiled) []Finding {
	var out []Finding
	for _, res := range all {
		if res.kind != "workflow" {
			continue
		}
		// A workflow is started, never self-starting: v2 has no triggers, so what runs
		// one is whatever declares `start` on it — a cron, a function, a gateway route.
		// Nothing declaring it is a pipeline that is never fed, which is the same
		// silence as a workload no ingress names.
		if !startedBy(all, res) {
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				"nothing starts it, so its first step is never fed",
				"A workflow does not run itself. Something has to declare `start` on it — a cron, a function, or a route — the same way anything else in this vocabulary is reached.", res.id})
		}

		steps := res.elements("steps")
		if len(steps) == 0 {
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				"has no steps, so it lowers to nothing and starting it does nothing",
				"A workflow IS its steps: with none, the queues it would become are not created and a start has nowhere to go.", res.id})
			continue
		}

		named := map[string]bool{}
		for _, step := range steps {
			named[field(step, "name")] = true
		}

		// A step that is BOTH the next in the line and somebody's error target runs on
		// success as well as on failure, which is almost never what a compensation step
		// is for: "put the stock back" after a charge that WORKED. The line has one
		// order and no branch, so the two roles cannot be told apart — the config reads
		// correctly and does the wrong thing.
		for i, step := range steps {
			if i == 0 {
				continue
			}
			name := field(step, "name")
			for _, other := range steps {
				if field(other, "on_error") != name || field(steps[i-1], "name") != field(other, "name") {
					continue
				}
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("step %q runs after %q AND is where %q sends failure", name, field(other, "name"), field(other, "name")),
					"It would run when the step before it succeeded and when it failed, which is not what a compensation step is for. A line has one order and no branch: give the handler its own workflow, or let failure land in the dead-letter queue.", res.id})
			}
		}

		// A start has to land on a step of THIS workflow: it is what the lowering writes
		// into the entry record, and a name that is not a step is a queue that was never
		// produced.
		if start := res.str("start"); start != "" && !named[start] {
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				fmt.Sprintf("starts at %q, which is not a step of this workflow", start),
				"A start lands on the named step's queue. Naming something else means a start goes to a queue that was never produced.", res.id})
		}

		for _, step := range steps {
			name := field(step, "name")
			// the default names no step on purpose: it is the terminal queue
			if target := field(step, "on_error"); target != "" && target != terminalStep && !named[target] {
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("step %q sends failure to %q, which is not a step of this workflow", name, target),
					"On error the run would jump to a step that does not exist, which is the same as having no handler at all — except it reads like it has one.", res.id})
			}
		}
	}
	return out
}

// startedBy reports whether anything declares a start on this workflow, resolved the
// way every access entry is: the entry's namespace, or the accessor's own scope and
// then its parents.
func startedBy(all []compiled, target compiled) bool {
	for _, res := range all {
		for label, e := range res.block(target.kind) {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if entryName(label, entry) != target.name {
				continue
			}
			for _, scope := range scopeChain(res.scope, field(entry, "namespace")) {
				if scope == target.scope {
					return true
				}
			}
		}
	}
	return false
}

// scopeAllowance is one scope's own `regions` block, and where it sits.
type scopeAllowance struct {
	parent   string // the scope path above this one; "" is the project root
	kind     string // what KIND of scope it is, for the finding
	name, id string
	topology string   // as declared here; empty means the parent's
	regions  []string // as declared here; empty means the parent's
	mesh     *bool    // as declared here; nil means the parent's
}

// declares is whether the scope wrote a `regions` block of its own.
func (s scopeAllowance) declares() bool { return s.topology != "" || len(s.regions) > 0 }

// scopeAllowances records the `regions` each scope declares, keyed by the scope path
// collect() files resources under. A namespace is a container, not a kind, so it
// never appears in `all`; and the walk covers every group ContainerKeys names, since
// a chain also passes through levels like `workflow/checkout`.
func scopeAllowances(root map[string]any) map[string]scopeAllowance {
	scopes := scopeGroups()
	out := map[string]scopeAllowance{"": {topology: stringIn(root, regionsTopology), regions: listAt(root, regionsIn), mesh: boolIn(root, regionsMesh)}}
	var walk func(scope map[string]any, path string)
	walk = func(scope map[string]any, path string) {
		for group, val := range scope {
			if !scopes[group] {
				continue
			}
			instances, ok := val.(map[string]any)
			if !ok {
				continue
			}
			for id, v := range instances {
				res, ok := v.(map[string]any)
				if !ok || !interp.HeldResource(kindRootNode(), group, id) {
					continue
				}
				name, _ := res["name"].(string)
				if name == "" {
					continue
				}
				child := strings.TrimPrefix(path+"/"+name, "/")
				out[child] = scopeAllowance{parent: path, kind: group, name: name, id: id,
					topology: stringIn(res, regionsTopology), regions: listAt(res, regionsIn), mesh: boolIn(res, regionsMesh)}
				walk(res, child)
			}
		}
	}
	walk(root, "")
	return out
}

const (
	regionsTopology = "regions/topology"
	regionsIn       = "regions/in"
	regionsMesh     = "regions/mesh"
)

func stringIn(fields map[string]any, key string) string {
	s, _ := fieldValue(fields, key).(string)
	return s
}

// resolvedRegions is how a scope runs: each field its own, else the nearest one above
// it. One region and no topology is single. Nothing anywhere is a nil list — wherever
// the Regions places it.
func resolvedRegions(scopes map[string]scopeAllowance, path string) (topology string, regions []string) {
	for {
		s, known := scopes[path]
		if !known {
			break
		}
		if topology == "" {
			topology = s.topology
		}
		if regions == nil && len(s.regions) > 0 {
			regions = s.regions
		}
		if path == "" {
			break
		}
		path = s.parent
	}
	if topology == "" && len(regions) == 1 {
		topology = TopologySingle
	}
	return topology, regions
}

// checkRegions: a scope narrows the regions it inherits and never widens them, and
// what it resolves to says how it runs in them. All of it spans documents, so only
// the audit sees it. A project with no `regions` anywhere is the zero-config project
// and is not checked.
func checkRegions(root map[string]any, all []compiled, in auditOf) []Finding {
	scopes := scopeAllowances(root)
	out := append(checkEnvironmentNames(root), checkEnvironmentRegions(root)...)

	paths := make([]string, 0, len(scopes))
	for path := range scopes {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	environment := environmentRegions(root, in.environment)
	for _, path := range paths {
		s := scopes[path]
		if !s.declares() {
			continue
		}
		kind, name := s.kind, s.name
		if path == "" {
			kind, name = "project", stringAt(root, "name")
		}
		finding := func(severity Severity, title, detail string) {
			out = append(out, Finding{severity, kind, name, s.parent, title, detail, s.id})
		}

		if path != "" {
			if _, above := resolvedRegions(scopes, s.parent); len(above) > 0 {
				for _, r := range s.regions {
					if !slices.Contains(above, r) {
						finding(Broken, fmt.Sprintf("runs in region %q, which the scope above it does not", r),
							"A scope narrows the regions it inherits and never widens them: a child may not run where its parent said nothing may.")
					}
				}
			}
		}

		topology, regions := resolvedRegions(scopes, path)
		switch {
		case topology != "" && len(regions) == 0:
			finding(Broken, fmt.Sprintf("is %s and names no region", topology),
				"A topology is how a scope runs across its regions. Name them here or above.")
		case topology == "" && len(regions) > 1:
			finding(Broken, fmt.Sprintf("runs in %d regions and does not say how", len(regions)),
				"Say failover to run in the first and fall back through the rest in order, or active to run in all of them at once.")
		case topology == TopologySingle && len(regions) > 1:
			finding(Broken, fmt.Sprintf("is single and runs in %d regions", len(regions)),
				"single runs in one region. Name that one, or say failover or active.")
		case topology == TopologyFailover && len(regions) == 1 && s.topology != "":
			finding(Broken, "fails over with one region",
				"failover falls back to the next region and there is none. Name a second, or say single.")
		case topology != TopologySingle && len(regions) == 1:
			finding(Note, fmt.Sprintf("is %s above and runs in %q alone", topology, regions[0]),
				"It narrowed its parent's regions to one, so it runs as single there.")
		case environment != nil && topology != TopologySingle && len(regions) > 1 && len(narrow(regions, environment)) == 1:
			finding(Note, fmt.Sprintf("is %s and runs in %q alone in %s", topology, narrow(regions, environment)[0], in.environment),
				"The environment keeps state in one of its regions, so it runs as single there.")
		}
	}

	return append(out, place(root, all, in)...)
}

// narrow is regions within the environment's, in regions' order. Never nil: a chain
// and an environment that share no region allow nothing, which is not the same
// statement as declaring nothing.
func narrow(regions, environment []string) []string {
	out := []string{}
	for _, r := range regions {
		if slices.Contains(environment, r) {
			out = append(out, r)
		}
	}
	return out
}

// checkEnvironmentNames: an environment's name, and a shadow's, is the key it is
// written under. It is spelled into the names the cloud generates and into file names, so it is one DNS
// label in lower case.
func checkEnvironmentNames(root map[string]any) []Finding {
	var out []Finding
	refuse := func(name string) {
		if IsDNSLabelString(name) {
			return
		}
		out = append(out, Finding{Broken, "environments", name, "",
			"is not one DNS label",
			"An environment's name is spelled into the names the cloud generates and into file names: lower case letters, digits and '-', starting and ending with a letter or digit, at most 63.", ""})
	}
	for _, env := range EnvironmentsIn(root) {
		refuse(env.Name)
		for _, shadow := range env.Shadows {
			refuse(shadow.Name)
		}
	}
	return out
}

// checkEnvironmentRegions: an environment narrows the project's regions and never
// widens them, as a namespace does; otherwise `regions: [ap]` under a project
// running only in `eu` would be honoured at runtime.
func checkEnvironmentRegions(root map[string]any) []Finding {
	allowed := listAt(root, regionsIn)
	if len(allowed) == 0 {
		return nil
	}

	var out []Finding
	for _, env := range EnvironmentsIn(root) {
		for _, region := range env.Regions {
			if slices.Contains(allowed, region) {
				continue
			}
			out = append(out, Finding{Broken, "environments", env.Name, "",
				fmt.Sprintf("keeps state in region %q, which the project does not run in", region),
				"An environment narrows the project's regions and never widens them: a deployment may not keep state where the project said nothing runs.", ""})
		}
	}
	return out
}

func checkLoweringCollisions(root map[string]any, produced interp.Lowered, all []compiled) []Finding {
	// What the compile PRODUCED is not authored, and the object holds both now. Without
	// this the check reported every generated resource as colliding with itself, which
	// is the audit accusing the compiler of its own work.
	authored := map[string]compiled{}
	for _, res := range all {
		if produced.Produced(res.id) {
			continue
		}
		authored[res.kind+"\x00"+res.scope+"\x00"+res.name] = res
	}

	var out []Finding
	for _, d := range LoweringPlan(root) {
		for _, res := range all {
			if res.kind+"/"+res.name != d.Of {
				continue
			}
			if collision, taken := authored[d.Kind+"\x00"+res.scope+"\x00"+d.Name]; taken {
				out = append(out, Finding{Broken, d.Kind, d.Name, res.scope,
					fmt.Sprintf("is authored here AND is what %s becomes", d.Of),
					"A transpiled resource takes the name too, and both would be the same key. Rename one — the authored one is the one you can see.", collision.id})
			}
		}
	}
	return out
}

// checkLoweredLinks reports a fault inside lowered config against what the author
// wrote: a workflow step naming a missing function leaves a produced queue with
// no consumer, so the finding names the workflow and step, with the lowering
// trail.
func checkLoweredLinks(root map[string]any, all []compiled) []Finding {
	// Keyed SCOPE-first, because lookupName walks up the scope and appends the rest of
	// the identity: the parts have to be in that order or every lookup misses.
	exists := map[string]bool{}
	for _, res := range all {
		exists[res.scope+"\x00"+res.kind+"\x00"+res.name] = true
	}

	plan := LoweringPlan(root)
	derived := map[string]bool{}
	for _, d := range plan {
		derived[d.Kind+"\x00"+d.Name] = true
	}

	var out []Finding
	for _, d := range plan {
		// A resource a lowering writes into has to exist: a step naming no function
		// leaves the produced queue with no consumer.
		for _, w := range d.Writes {
			if w.On.Kind == "" || derived[w.On.Kind+"\x00"+w.On.Name] {
				continue // the derived resource, or another part of the same lowering
			}
			scope := w.On.Scope
			if scope == "" {
				scope = d.Scope
			}
			if lookupName(exists, w.On.Kind+"\x00"+w.On.Name, scope) {
				continue
			}
			out = append(out, Finding{Broken, d.Source.Kind, d.Source.Name, d.Source.Scope,
				fmt.Sprintf("%s %s/%s, which does not exist", w.Value, w.On.Kind, w.On.Name),
				"Found in what this becomes rather than in what you wrote: " + d.Trail() +
					". The name is carried through the lowering unchanged, so fixing it where it is written fixes this.", d.Source.ID})
		}

		// So does the resource an access entry points at. The target is in the write's
		// path (`<kind>/<label>/ops`), and when the accessor is itself produced the path
		// is the only place a misspelling shows.
		for _, w := range d.Writes {
			if len(w.Path) != 3 || w.Path[2] != accessOps {
				continue
			}
			kind, name := w.Path[0], w.Path[1]
			if derived[kind+"\x00"+name] || !isResourceKind(kind) {
				continue
			}
			// the entry says where to look, and a bare name resolves outward from the
			// scope the accessor is in
			scope := d.Scope
			if ns := entryScopeOf(d.Writes, kind, name); ns != "" {
				scope = ns
			}
			if lookupName(exists, kind+"\x00"+name, scope) {
				continue
			}
			out = append(out, Finding{Broken, d.Source.Kind, d.Source.Name, d.Source.Scope,
				fmt.Sprintf("%s %s/%s, which does not exist", w.Value, kind, name),
				"Found in what this becomes rather than in what you wrote: " + d.Trail() +
					". The name is carried through the lowering unchanged, so fixing it where it is written fixes this.", d.Source.ID})
		}
	}
	return out
}

// entryScopeOf is the namespace a lowering wrote on the same access entry, when it wrote
// one: the pair of writes that make an entry are `<kind>/<label>/ops` and
// `<kind>/<label>/namespace`, and only the second says where the name resolves.
func entryScopeOf(writes []interp.Written, kind, name string) string {
	for _, w := range writes {
		if len(w.Path) == 3 && w.Path[0] == kind && w.Path[1] == name && w.Path[2] == accessScope {
			return w.Value
		}
	}
	return ""
}

// lookupName is lookupWorld's question without the world: does this key exist in this
// scope, or in one of its parents. The key carries whatever identity the caller needs
// beyond the scope — a bare name, or a kind and a name.
func lookupName(known map[string]bool, name, scope string) bool {
	scope = strings.TrimPrefix(scope, "/")
	for {
		if known[scope+"\x00"+name] {
			return true
		}
		if scope == "" {
			return false
		}
		if cut := strings.LastIndex(scope, "/"); cut >= 0 {
			scope = scope[:cut]
		} else {
			scope = ""
		}
	}
}

// checkAccessDuplicates: two labels in one access group resolving to the same
// target. Map order is not the author's, so whichever entry's ops are visited
// last would silently win.
func checkAccessDuplicates(all []compiled) []Finding {
	byName := map[string]compiled{}
	for _, res := range all {
		byName[res.kind+"\x00"+res.scope+"\x00"+res.name] = res
	}
	find := func(kind, name, own, ns string) (compiled, bool) {
		for _, scope := range scopeChain(own, ns) {
			if r, ok := byName[kind+"\x00"+scope+"\x00"+name]; ok {
				return r, true
			}
		}
		return compiled{}, false
	}

	var out []Finding
	for _, res := range all {
		for _, kind := range Kinds() {
			labelsOf := map[string][]string{} // target id -> the labels that reach it
			for label, e := range res.block(kind) {
				entry, ok := e.(map[string]any)
				if !ok {
					continue
				}
				name := entryName(label, entry)
				to, found := find(kind, name, res.scope, field(entry, accessScope))
				if !found {
					continue // unresolvable is checkReachable's business, not this one's
				}
				labelsOf[to.id] = append(labelsOf[to.id], label)
			}
			for _, labels := range labelsOf {
				if len(labels) < 2 {
					continue
				}
				sort.Strings(labels)
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("reaches the same %s under %d different names: %s", kind, len(labels), strings.Join(labels, ", ")),
					"Two entries that resolve to one resource are two labels for one fact, and only one of them is doing anything — whichever the compiler visits last silently wins. Keep one.", res.id})
			}
		}
	}
	return out
}

// checkDatabaseOps: an entry may only ask for verbs its target database's type
// has. `database` declares the union of its data models' verbs because an access
// block loads before its target resolves, so `ops: [query]` on a kv store passes
// load and is refused here, where the target's `type` is known. Lowered entries
// are checked the same way; an unresolved entry is checkReachable's.
func checkDatabaseOps(all []compiled) []Finding {
	byName := map[string]compiled{}
	for _, res := range all {
		byName[res.kind+"\x00"+res.scope+"\x00"+res.name] = res
	}

	var out []Finding
	for _, res := range all {
		for label, e := range res.block("database") {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			name := entryName(label, entry)
			var target compiled
			found := false
			for _, scope := range scopeChain(res.scope, field(entry, accessScope)) {
				if r, ok := byName["database\x00"+scope+"\x00"+name]; ok {
					target, found = r, true
					break
				}
			}
			if !found {
				continue
			}
			// A target whose type did not compile is a broken database, reported
			// against the database rather than against everyone who named it.
			t, known := databaseTypeOf(target.str("type"))
			if !known {
				continue
			}
			for _, op := range ops(entry) {
				if slices.Contains(t.ops.Names(), op) {
					continue
				}
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("asks to %s database/%s, which is a %s database and has %s",
						op, name, t.name, strings.Join(t.ops.Names(), ", ")),
					fmt.Sprintf("A database's verbs are its TYPE's: %s. Either the op is wrong, or this is the wrong database to be naming.", strings.Join(t.ops.Names(), ", ")),
					res.id})
			}
		}
	}
	// A map has no order, so two runs would otherwise report the same faults in
	// different sequences.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			return out[i].Scope < out[j].Scope
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Title < out[j].Title
	})
	return out
}

// checkHandlerPorts: only a workload that listens has ports; the schema cannot
// condition the handler's port field on the kind.
func checkHandlerPorts(all []compiled) []Finding {
	var out []Finding
	for _, res := range all {
		for _, h := range res.handoffs() {
			if h.port == "" || h.kind == "" || h.kind == "service" {
				continue
			}
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				fmt.Sprintf("names port %q on a %s", h.port, h.kind),
				fmt.Sprintf("A %s does not listen on ports — only a service does — so there is nothing for this name to refer to.", h.kind), res.id})
		}
	}
	return out
}

// checkPortNames: a port is named, never numbered, so a name nothing declares
// compiles clean and fails only when a connection has nowhere to land. A service's
// probes and deliveries name its own ports; a handler, forward or serve naming a
// service, and a model inferring on one, name that service's.
func checkPortNames(all []compiled) []Finding {
	byScope := map[string]compiled{}
	byID := map[string]compiled{}
	for _, res := range all {
		if res.kind == "service" {
			byScope[res.scope+"\x00"+res.name] = res
			byID[res.id] = res
		}
	}
	lookup := func(own, ns, name string) (compiled, bool) {
		if svc, ok := byID[name]; ok {
			return svc, true
		}
		for _, scope := range scopeChain(own, ns) {
			if svc, ok := byScope[scope+"\x00"+name]; ok {
				return svc, true
			}
		}
		return compiled{}, false
	}

	var out []Finding
	refuse := func(res compiled, port, title string, svc compiled) {
		declared := slices.Sorted(maps.Keys(svc.block("ports")))
		said := "no port"
		if len(declared) > 0 {
			said = strings.Join(declared, ", ")
		}
		out = append(out, Finding{Broken, res.kind, res.name, res.scope,
			fmt.Sprintf("%s, which declares %s", title, said),
			fmt.Sprintf("A port is reached by the name it is given under the service's `ports:`, and %s declares none called %q, so a connection made to it has nowhere to land.", svc.name, port), res.id})
	}

	for _, res := range all {
		if res.kind == "service" {
			ports := res.block("ports")
			own := func(port, where string) {
				if _, ok := ports[port]; port != "" && !ok {
					refuse(res, port, fmt.Sprintf("%s names port %q", where, port), res)
				}
			}
			for _, probe := range []string{"readiness", "liveness"} {
				if res.at(probe, "kind") == "http" {
					own(res.at(probe, "http", "port"), "its "+probe+" probe")
				}
			}
			for group, val := range res.fields {
				entries, ok := val.(map[string]any)
				if !ok {
					continue
				}
				for target, e := range entries {
					if entry, ok := e.(map[string]any); ok {
						p, _ := fieldValue(entry, "deliver/port").(string)
						own(p, fmt.Sprintf("its delivery from %s/%s", group, target))
					}
				}
			}
		}

		reach := func(name, ns, port string) {
			if name == "" || port == "" {
				return
			}
			if svc, ok := lookup(res.scope, ns, name); ok {
				if _, declared := svc.block("ports")[port]; !declared {
					refuse(res, port, fmt.Sprintf("reaches port %q on service %s", port, svc.name), svc)
				}
			}
		}
		for _, h := range res.handoffs() {
			if h.kind == "service" {
				reach(h.name, h.ns, h.port)
			}
		}
		if res.at("inference", "kind") == "local" {
			reach(res.at("inference", "local", "name"), res.at("inference", "local", "namespace"), res.at("inference", "local", "port"))
		}
	}
	return out
}

// A door is a kind matching what arrives against an ordered list: mail by its
// recipient, a session by its user.
type door struct {
	list, match, unit, wildcard string
	valid                       *regexp.Regexp
}

func doorsOf() map[string]door {
	return map[string]door{
		"smtp": {"routes", "to", "a recipient", "*", regexp.MustCompile(`^[a-z0-9!#$%&'*+/=?^_{|}~-]+(\.[a-z0-9!#$%&'*+/=?^_{|}~-]+)*$`)},
		"ssh":  {"routes", "user", "a user", "*", regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)},
	}
}

// entryAt is a field of a list entry, which nests a block's fields a level down.
func entryAt(el map[string]any, segments ...string) string {
	v, _ := valueAt(el, segments...).(string)
	return v
}

// checkDoors: what a mail or session door can get wrong. Its entries are a list,
// whose references the compiler keeps as names, so each target is resolved here;
// the list is matched in order, so an entry nothing can reach is refused, as is a
// domain received for twice or outside the project's zones.
func checkDoors(all []compiled, byKind map[string][]compiled) []Finding {
	known := map[string]bool{}
	for _, res := range all {
		known[res.kind+"\x00"+res.scope+"\x00"+res.name] = true
	}
	exists := func(kind, name, own, ns string) bool {
		for _, scope := range scopeChain(own, ns) {
			if known[kind+"\x00"+scope+"\x00"+name] {
				return true
			}
		}
		return false
	}

	var out []Finding
	refuse := func(res compiled, title, detail string) {
		out = append(out, Finding{Broken, res.kind, res.name, res.scope, title, detail, res.id})
	}

	zones := map[string]string{}
	for _, z := range byKind["zone"] {
		zones[z.id] = canonicalName(z.str("fqdn"))
	}
	received := map[string]compiled{}
	mail := slices.Clone(byKind["smtp"])
	slices.SortFunc(mail, func(a, b compiled) int { return strings.Compare(a.scope+"/"+a.name, b.scope+"/"+b.name) })
	for _, m := range mail {
		domain := canonicalName(m.str("domain"))
		if !inAnyZone(domain, zones) {
			refuse(m, fmt.Sprintf("receives mail for %s, which is in no zone of this project", domain),
				"MX for a domain is published by its zone, and the cloud receives mail only for domains proven the project's. Declare the zone, or receive for a domain in one.")
		}
		if other, ok := received[domain]; ok {
			refuse(m, fmt.Sprintf("receives mail for %s, as smtp %s does", domain, other.name),
				"One domain's mail goes to one place, or which routes apply would depend on which was read first. Merge their routes into one.")
			continue
		}
		received[domain] = m
	}

	for kind, d := range doorsOf() {
		for _, res := range byKind[kind] {
			entries := res.elements(d.list)
			if len(entries) == 0 {
				refuse(res, fmt.Sprintf("has no %s, so nothing it receives goes anywhere", d.list),
					fmt.Sprintf("Add %s naming where %s goes.", d.list, d.unit))
				continue
			}
			seen := map[string]bool{}
			wild := false
			for _, el := range entries {
				match := field(el, d.match)
				switch {
				case match != d.wildcard && !d.valid.MatchString(match):
					refuse(res, fmt.Sprintf("matches %s %q, which is not one", d.unit, match),
						fmt.Sprintf("%s is matched exactly, in lower case, or %q matches any.", title(d.match), d.wildcard))
				case wild:
					refuse(res, fmt.Sprintf("matches %q after %q, so it is never reached", match, d.wildcard),
						fmt.Sprintf("Entries match in order and %q takes everything. Move it last.", d.wildcard))
				case seen[match]:
					refuse(res, fmt.Sprintf("matches %q twice, so the second is never reached", match),
						"Entries match in order and the first takes it. Remove one.")
				}
				seen[match] = true
				wild = wild || match == d.wildcard

				target, name, ns := entryAt(el, "target", "kind"), entryAt(el, "target", "name"), entryAt(el, "target", "namespace")
				if !exists(target, name, res.scope, ns) {
					refuse(res, fmt.Sprintf("sends %q to %s %s, which this project does not have", match, target, name),
						"Name a resource of the project, in the namespace it lives in.")
				}
				if kind == "smtp" && target == "storage" && entryAt(el, "target", "path") == "" {
					refuse(res, fmt.Sprintf("keeps %q in storage %s and says nowhere in it", match, name),
						"A message is kept at the storage path, filled for each one, e.g. \"{domain}/{local}/{date}/{id}.eml\". Write one, with {id} in it.")
				}
			}
		}
	}
	return out
}

// checkDelegatedFills: a resource whose serving block lives in its own repository,
// compiled without that block. A finding rather than a refusal, since a first
// deploy has no artifact yet; never silence, since a fill broken for weeks
// produces the same object. Unlike Resolver's stub, an unwired caller gets the
// finding.
func checkDelegatedFills(obj map[string]any, all []compiled) []Finding {
	filled := interp.MountedOf(obj)

	var out []Finding
	for _, res := range all {
		if res.at("source", "config") == "" {
			continue
		}
		if _, read := filled[res.id]; read {
			continue
		}
		out = append(out, Finding{Check, res.kind, res.name, res.scope,
			"its serving block was not read from " + res.at("source", "git"),
			"This resource says `source.config: " + res.at("source", "config") + "`, so what it serves is decided in that repository -- and this compile did not read it. What was compiled is whatever this repository says instead. That is correct for a first deploy, and it is what a broken fetch also looks like, so it is reported rather than assumed.", res.id})
	}
	return out
}

// checkBusIsGuarded: a gateway with a route attaching a browser to a bus must name an
// authorizer. An attachment is a standing subscription to an n:n topic, so an
// unguarded one leaves the topic readable by anyone who knows the name. A transformer
// can refuse but is not the policy. The guard is the gateway's (http-authorizer
// world), not the bus's, whose authorizer is asked about a workload caller a browser
// cannot fill.
func checkBusIsGuarded(all []compiled, byKind map[string][]compiled) []Finding {
	var out []Finding
	for _, res := range all {
		if res.at("authorizer", "name") != "" {
			continue
		}
		for i, route := range res.routes() {
			if entryAt(route, "handler", "kind") != "bus" {
				continue
			}
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				fmt.Sprintf("route #%d attaches to a bus and nothing decides who may", i+1),
				"Whoever completes the websocket handshake here receives everything published to the topic from then on. Name an `authorizer:` on the gateway — a function in the http-authorizer world, asked about the request and answering with the ops the caller gets. The bus's own `authorizer:` cannot do it: that one is asked about a workload caller, and a browser is not one.", res.id})
		}
	}
	return out
}

// checkExternal: the two questions tcc cannot answer on its own, handed to the caller.
func checkExternal(all []compiled, r Resolver) []Finding {
	var out []Finding
	for _, res := range all {
		if fqdn := res.str("fqdn"); fqdn != "" && res.kind == "zone" {
			if err := r.ZoneDelegated(fqdn); err != nil {
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("zone %q does not answer here", fqdn),
					err.Error(), res.id})
			}
		}
		if image := res.at("source", "image"); image != "" {
			// The pull secret is a reference, `{secret: <id>}`; read as a string it would
			// ask whether the image pulls anonymously.
			if err := r.ImagePullable(image, res.at("source", "image_pull_secret", "name")); err != nil {
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("image %q cannot be pulled", image),
					err.Error(), res.id})
			}
		}
	}
	return out
}

// CheckLoweredOps: every op a lowering asks for is a verb its target kind
// declares. interp.CheckLowerings cannot ask, having no word for a verb; without
// this a mistyped op fails the second compile against a document nobody wrote.
func CheckLoweredOps(root *Node) []string {
	ops := AccessEntryShape().Ops
	var problems []string
	for _, w := range interp.DeclaredWrites(root) {
		// An access entry is <kind>/<name>/<ops>; anything else a lowering writes is an
		// ordinary field and has no verb to check.
		if len(w.Path) != 3 {
			continue
		}
		if last, fixed := w.Path[2].Literal(); !fixed || last != ops {
			continue
		}
		// A write landing on what its own lowering produced arrives with the produced
		// kind already in the path.
		kind, fixed := w.Path[0].Literal()
		if !fixed {
			continue
		}
		op, fixed := w.Value.Literal()
		if !fixed {
			continue // a value the plan fills in is not a verb anybody wrote
		}
		if _, ok := EffectOf(kind, op); !ok {
			problems = append(problems, fmt.Sprintf(
				"%s lowers into %s and asks for %q on a %s, which does not do that; it has %s",
				w.From, w.Into, op, kind, strings.Join(opNames(kind), ", ")))
		}
	}
	sort.Strings(problems)
	return slices.Compact(problems)
}

// checkAuthoredBuiltins: `source: {builtin: …}` names a program the platform
// ships and only a lowering may set it, so the branch is legal exactly where the
// lowering record shows the compiler put it.
func checkAuthoredBuiltins(low interp.Lowered, all []compiled) []Finding {
	var out []Finding
	for _, res := range all {
		name := res.at("source", "builtin")
		if name == "" || low.Produced(res.id) {
			continue
		}
		out = append(out, Finding{Broken, res.kind, res.name, res.scope,
			fmt.Sprintf("names the built-in program %q, which is not an author's to name", name),
			"`source: {builtin: …}` is how a lowering says a workload's code is the platform's own — the agent loop, a workflow's step driver. The set is closed by what the runtime ships, so a resource somebody wrote can only name something that is not there. Point the package's `source` at this repository, a git URL or an image.",
			res.id})
	}
	return out
}

// boolIn is the flag at key, nil when it is not written.
func boolIn(m map[string]any, key string) *bool {
	if b, ok := fieldValue(m, key).(bool); ok {
		return &b
	}
	return nil
}

// meshed is whether a scope's instances are connected: the nearest `regions/mesh` up
// its chain.
func meshed(scopes map[string]scopeAllowance, path string) bool {
	for {
		s, known := scopes[path]
		if !known {
			return false
		}
		if s.mesh != nil {
			return *s.mesh
		}
		if path == "" {
			return false
		}
		path = s.parent
	}
}

// checkMeshes: a mesh connects a scope's instances, so the scope runs in two regions
// or more.
func checkMeshes(root map[string]any) []Finding {
	scopes := scopeAllowances(root)
	var out []Finding
	for path, s := range scopes {
		if s.mesh == nil || !*s.mesh {
			continue
		}
		if _, in := resolvedRegions(scopes, path); len(in) < 2 {
			kind, name := s.kind, s.name
			if path == "" {
				kind, name = "project", stringAt(root, "name")
			}
			out = append(out, Finding{Broken, kind, name, s.parent,
				"is meshed and runs in fewer than two regions, so there is nothing to connect",
				"A mesh connects every instance of a scope across the regions it runs in. Give it more than one region, or drop the mesh.", s.id})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Scope+out[i].Name < out[j].Scope+out[j].Name })
	return out
}

// checkReplications: a replication copies something its namespace runs in more than
// one region, between regions it runs in, and its namespace has a mesh for the
// copies to travel through. All of
// it spans documents, so only the audit sees it.
func checkReplications(root map[string]any, all []compiled) []Finding {
	find := finder(all)
	scopes := scopeAllowances(root)
	var out []Finding
	for _, res := range all {
		kind := res.at("of", "kind")
		if res.kind != "replication" || kind == "" {
			continue
		}
		broken := func(title, detail string) {
			out = append(out, Finding{Broken, res.kind, res.name, res.scope, title, detail, res.id})
		}
		name := res.at("of", "name")
		target, ok := find(kind, name, res.scope, res.at("of", "namespace"))
		if !ok {
			broken(fmt.Sprintf("replicates %s/%s, which does not exist", kind, name),
				"What a replication copies is named like any reference: by name, in its namespace.")
			continue
		}
		_, in := resolvedRegions(scopes, target.scope)
		if len(in) < 2 {
			broken(fmt.Sprintf("replicates %s/%s, which runs in fewer than two regions", kind, name),
				"A copy is kept in another region its namespace runs in. Give the namespace more than one region, or drop the replication.")
			continue
		}
		between := listAt(res.fields, "between")
		if len(between) < 2 {
			broken("replicates between fewer than two regions", "A replication keeps copies in two or more regions.")
		}
		for _, r := range between {
			if !slices.Contains(in, r) {
				broken(fmt.Sprintf("replicates in %q, where %s/%s does not run", r, kind, name),
					"A copy is kept only where what is replicated runs: "+strings.Join(in, ", ")+".")
			}
		}
		if !meshed(scopes, target.scope) {
			broken(fmt.Sprintf("replicates %s/%s, whose namespace is not meshed", kind, name),
				"The copies travel through the namespace's mesh, and nothing else connects its regions. Set `regions: {mesh: true}` on it.")
		}
	}
	return out
}
