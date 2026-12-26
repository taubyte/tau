package schema

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/taubyte/tau/pkg/tcc/engine"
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

// before orders findings by what they are about, then by what they say.
func (f Finding) before(o Finding) bool {
	return cmp.Or(
		strings.Compare(f.Kind, o.Kind), strings.Compare(f.Scope, o.Scope), strings.Compare(f.Name, o.Name),
		strings.Compare(f.Title, o.Title), strings.Compare(f.Detail, o.Detail), strings.Compare(f.ID, o.ID),
	) < 0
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

func compiledOf(in interp.Instance) compiled {
	return compiled{kind: in.Kind, name: in.Name, scope: in.Scope, id: in.ID, fields: in.Fields}
}

// AuditOption narrows what an audit can know about the compile it is reading.
type AuditOption func(*auditOf)

type auditOf struct {
	environment string
	regions     Regions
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
	if inner, ok := obj[interp.ObjectKey].(map[string]any); ok {
		return inner
	}
	return obj
}

// AuditIn names the environment the object was compiled for, which the object
// itself no longer says; without it the region checks cannot pick a list.
func AuditIn(environment string) AuditOption {
	return func(a *auditOf) { a.environment = environment }
}

// audit is what every check is handed: one compiled object, read once.
type audit struct {
	*interp.Checked
	root     map[string]any // the project inside the object
	all      []compiled
	byKind   map[string][]compiled
	byID     map[string]compiled
	pkgs     map[string]compiled
	names    []Reachable
	resolver Resolver
	in       auditOf
}

// check is a cross-resource check of this vocabulary, declared on the kind it holds
// to, or on the root when it holds the whole project.
type check = interp.Check[*audit, Finding]

func checks(declared ...check) NodeOption { return interp.Checks(declared...) }

func newAudit(obj map[string]any, r Resolver, in auditOf) *audit {
	a := &audit{Checked: interp.NewChecked(kindRootNode(), obj), root: projectOf(obj), resolver: r, in: in,
		byKind: map[string][]compiled{}, byID: map[string]compiled{}}
	for _, res := range a.Resources() {
		c := compiledOf(res)
		a.all = append(a.all, c)
		a.byKind[c.kind] = append(a.byKind[c.kind], c)
		a.byID[c.id] = c
	}
	a.pkgs = packagesByID(a.byKind)
	a.names = ReachableNames(obj)
	return a
}

// held is the instances a check was handed, as this vocabulary reads them.
func held(in []interp.Instance) []compiled {
	out := make([]compiled, 0, len(in))
	for _, i := range in {
		out = append(out, compiledOf(i))
	}
	return out
}

// Audit runs every cross-resource check the schema declares over a compiled object.
func Audit(obj map[string]any, r Resolver, opts ...AuditOption) []Finding {
	if r == nil {
		r = StubResolver()
	}
	a := newAudit(obj, r, auditOptions(opts))
	out := interp.RunChecks[*audit, Finding](kindRootNode(), a.Checked, a)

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

// collect is every resource of a compiled project, carrying its scope.
func collect(project map[string]any) []compiled {
	var out []compiled
	for _, in := range Resources(project) {
		out = append(out, compiledOf(in))
	}
	return out
}

func isResourceKind(kind string) bool {
	_, ok := engine.ResourceOf(engine.KindOf(KindRoot(), kind))
	return ok
}

// at reads a value nested under a key — a reference is a block, so its id sits at
// <field>/name rather than on the field itself.
func (r compiled) at(segments ...string) string {
	// A caller may hand a joined key — InboundBlocks yields "route/handler" — and a
	// field's identity IS its key joined, so valueAt walks both spellings the same.
	s, _ := valueAt(r.fields, segments...).(string)
	return s
}

// valueAt walks one level of an object per segment, and a segment holding "/" is a
// joined key walked a level per part. An attribute's identity is its key joined by
// "/", so `fieldValue(fields, "memory/embedder/name")` and this are the same question
// asked two ways.
func valueAt(fields map[string]any, segments ...string) any {
	var cur any = fields
	for _, seg := range segments {
		for more := true; more; {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil
			}
			var head string
			head, seg, more = strings.Cut(seg, "/")
			cur = m[head]
		}
	}
	return cur
}

// fieldValue reads a field by its identity — the key, joined.
func fieldValue(fields map[string]any, field string) any {
	return valueAt(fields, field)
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

// refKey is where a reference of kind written in scope own points, as a key: kind, scope
// and name.
func refKey(kind, own, path string) string {
	scope, name := RefPath(own, path)
	return kind + "\x00" + scope + "\x00" + name
}

// handoff is one block where a resource hands traffic on, and what it names: the
// kind its author picked, the path to it and the port.
type handoff struct{ kind, name, port string }

// handoffs is every block of r that hands traffic on, on the resource and on the
// entries of its lists (a gateway's routes), in the order written.
func (r compiled) handoffs() []handoff {
	var out []handoff
	for _, ref := range references() {
		if !ref.Serves || ref.In != "" || ref.On != r.kind {
			continue
		}
		kind := ref.Kind
		if ref.KindFrom != "" {
			kind = r.at(ref.KindFrom)
		}
		block := strings.TrimSuffix(ref.Field, "/name")
		out = append(out, handoff{kind, r.at(ref.Field), r.at(block, "port")})
	}
	for _, b := range entryInboundBlocks() {
		if b.on != r.kind {
			continue
		}
		for _, el := range r.elements(b.in) {
			out = append(out, handoff{entryAt(el, b.prefix, "kind"), entryAt(el, b.prefix, "name"), entryAt(el, b.prefix, "port")})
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

// reachable: an ingress names a workload, or something delivers work to it, or
// nothing ever starts it.
type reachable struct{}

func (reachable) Check(a *audit, _ []interp.Instance) []Finding {
	all := a.all
	fronted := map[string]bool{}
	for _, res := range all {
		// The ways something is reached, derived from the references whose kind the
		// author picks rather than listed here — a list is a copy, and a copy goes
		// stale the next time a kind gains an inbound block.
		for _, h := range res.handoffs() {
			if h.kind != "" && h.name != "" {
				fronted[refKey(h.kind, res.scope, h.name)] = true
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
				if path, _ := fieldValue(el, r.Field).(string); path != "" && kind != "" {
					fronted[refKey(kind, res.scope, path)] = true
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
		if fronted[res.kind+"\x00"+res.scope+"\x00"+res.name] {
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

// portsFed: a port nothing targets is dead config that reads as working.
type portsFed struct{}

func (portsFed) Check(a *audit, in []interp.Instance) []Finding {
	all := a.all
	var out []Finding
	for _, res := range held(in) {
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
				if h.port != "" && refKey(h.kind, other.scope, h.name) == res.kind+"\x00"+res.scope+"\x00"+res.name {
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

// delivery: a container has no host ABI, so an item has to be posted to a port
// it declared. A WASM workload is dispatched and needs none.
type delivery struct{}

func (delivery) Check(a *audit, _ []interp.Instance) []Finding {
	all, pkgs := a.all, a.pkgs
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
	if p, ok := pkgs[res.at("package")]; ok {
		return p.str("type")
	}
	if engines := EnginesOf(res.kind); len(engines) == 1 {
		return engines[0]
	}
	return ""
}

// variables: a variable delivered as a file needs a path to be mounted at.
type variables struct{}

func (variables) Check(a *audit, _ []interp.Instance) []Finding {
	all := a.all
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

// packages: what a package's type, source and build say has to agree, across
// fields no single switch reaches.
//
//	an image AND a build          the image is finished; nothing the build says would run
//	an image that is not oci      an image is what an oci package is
//	a Dockerfile that is not oci  a Dockerfile makes an image
//	oci with neither              there is no image and no recipe for one
//	steps with no output          the build would leave nothing to take
//	a Dockerfile with an output   its artifact is the image it makes
type packages struct{}

func (packages) Check(_ *audit, in []interp.Instance) []Finding {
	var out []Finding
	broken := func(res compiled, what, why string) {
		out = append(out, Finding{Broken, res.kind, res.name, res.scope, what, why, res.id})
	}
	for _, res := range held(in) {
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
		if language, entry := res.at(warpPackage, "language"), res.at(warpPackage, "entry"); typ == warpPackage && language != "" && entry != "" &&
			!slices.Contains(languageExtensions[language], path.Ext(entry)) {
			broken(res, fmt.Sprintf("is written in %s and its entry is %s", language, entry),
				fmt.Sprintf("An entry in %s ends in %s. Name the module warp runs first, or the language it is in.", language, strings.Join(languageExtensions[language], " or ")))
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

// workloadPackages: a workload runs on its package's tier, which its kind has
// to be able to run, and a wasm component is entered through a named export.
type workloadPackages struct{}

func (workloadPackages) Check(a *audit, _ []interp.Instance) []Finding {
	all, pkgs := a.all, a.pkgs
	var out []Finding
	for _, res := range all {
		p, ok := pkgs[res.at("package")]
		if !ok {
			continue // nothing named, or unresolved: the reference's to refuse
		}
		tier := p.str("type")
		engines := EnginesOf(res.kind)
		if len(engines) == 0 {
			continue // names a package it runs nothing of: a website is its files (servedFiles)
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

// mountedSites: a static site built for / and mounted at /docs answers every page
// with a 404 unless the prefix is stripped, and the config looks entirely correct while
// it does. tcc knows both halves — the route's path and that the handler is a package's
// files — so it is the one that can say.
type mountedSites struct{}

func (mountedSites) Check(_ *audit, in []interp.Instance) []Finding {
	var out []Finding
	for _, res := range held(in) {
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

// gatewayRoutes: a gateway that routes has routes to try, and a route an earlier one
// always answers first is a route nothing reaches.
type gatewayRoutes struct{}

func (gatewayRoutes) Check(_ *audit, in []interp.Instance) []Finding {
	var out []Finding
	for _, res := range held(in) {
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

// namesInZones: a certificate covers only names in the project's zones, which cm
// proves before it orders one.
type namesInZones struct{}

func (namesInZones) Check(a *audit, in []interp.Instance) []Finding {
	zones := zonesOf(a)
	var out []Finding
	for _, c := range held(in) {
		for _, n := range listAt(c.fields, "names") {
			if !inAnyZone(strings.TrimPrefix(canonicalName(n), "*."), zones) {
				out = append(out, Finding{Broken, c.kind, c.name, c.scope,
					fmt.Sprintf("covers %s, which is in no zone of this project", n),
					"The cloud orders a certificate only for names in your zones, once it has proven they are yours. Declare the zone, or remove the name.", c.id})
			}
		}
	}
	return out
}

// zonesOf is every zone's apex, by the zone's id.
func zonesOf(a *audit) map[string]string {
	zones := map[string]string{}
	for _, z := range a.byKind["zone"] {
		zones[z.id] = canonicalName(z.str("fqdn"))
	}
	return zones
}

// startTLS: a proxy upgrades with STARTTLS only a protocol whose opening it speaks.
type startTLS struct{}

func (startTLS) Check(_ *audit, in []interp.Instance) []Finding {
	var out []Finding
	for _, p := range held(in) {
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
	return out
}

// coveredNames: nothing names a certificate, so its names are the whole of what it
// serves. A name a zone injects onto a gateway, or onto a proxy that terminates, is
// served with the certificate covering it most exactly: exactly one has to. A
// generated name needs none, the cloud certifying its own names.
type coveredNames struct{}

func (coveredNames) Check(a *audit, _ []interp.Instance) []Finding {
	var out []Finding
	for _, r := range a.names {
		res, ok := a.byID[r.ID]
		zone, inZone := a.byID[r.Zone]
		if r.Generated || !ok || !inZone || res.kind == "proxy" && !slices.Contains(terminating, res.at("tls", "mode")) {
			continue
		}
		best := bestCertificates(a.byKind["certificate"], r.Fqdn)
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

// generatedLabels refuses two resources whose ids hash to one generated
// label. Every resource is checked, not only those answering on a name today, so a
// resource that starts answering never meets a collision the compile let in.
type generatedLabels struct{}

func (generatedLabels) Check(a *audit, _ []interp.Instance) []Finding {
	all := a.all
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

// injects: what a zone's entries can get wrong that no field refuses alone.
// Each points a name at exactly one resource the project has; a proxy owns its
// address, so a name pointed at one is pointed at nothing else; an external zone
// is answered by another provider, so it carries no answers of this cloud's; and
// no two resources answer on one injected name.
type injects struct{}

func (injects) Check(a *audit, in []interp.Instance) []Finding {
	found := locatedOf(a.all)
	byID := found.byID

	var out []Finding
	for _, z := range held(in) {
		if z.str("type") == externalZone && (len(listAt(z.fields, "records")) > 0 || z.at("resolver") != "") {
			out = append(out, Finding{Broken, z.kind, z.name, z.scope,
				"is external and carries records or a resolver",
				"Another provider answers for an external zone, so nothing here is served. Write them at that provider, or make the zone hosted.", z.id})
		}
		for _, el := range z.elements(injectKey) {
			kind, name := injectTarget(el)
			if _, ok := injected(el, z.scope, found); !ok {
				out = append(out, Finding{Broken, z.kind, z.name, z.scope,
					fmt.Sprintf("injects %s onto %s %s, which this project does not have", field(el, "name"), kind, name),
					"Name a resource of the project, in the namespace it lives in.", z.id})
			}
		}
	}

	at := map[string][]Reachable{}
	for _, r := range a.names {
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
			continue // generatedLabels names it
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

// servedFiles: a website is the files of an assets package. It is said where it was
// written; the gateway it became would only say it again.
type servedFiles struct{}

func (servedFiles) Check(a *audit, in []interp.Instance) []Finding {
	var out []Finding
	for _, res := range held(in) {
		if p, ok := a.pkgs[res.at("package")]; ok && p.str("type") != assetsPackage {
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				fmt.Sprintf("serves package %s, which is of type %s", p.name, p.str("type")),
				"A website is the files of an assets package. Name one, or route to the workload that runs this package.", res.id})
		}
	}
	return out
}

// servedPackages: a gateway serves a package's built files itself, and only an assets
// package is files; any other type is something to run, which a route reaches through
// the workload that runs it.
type servedPackages struct{}

func (servedPackages) Check(a *audit, in []interp.Instance) []Finding {
	var out []Finding
	for _, res := range held(in) {
		if a.Lowered.Produced(res.id) {
			continue
		}
		for _, route := range res.routes() {
			if entryAt(route, "handler", "kind") != "package" {
				continue
			}
			found, ok := a.Find("package", res.scope, entryAt(route, "handler", "name"))
			p := compiledOf(found)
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

// worldsMatch: every USE of a function is a place tcc can see, and the function
// says which world it was built against. Comparing the two is what turns "compiles
// clean, fails on live traffic" into an error at compile.
type worldsMatch struct{}

func (worldsMatch) Check(a *audit, in []interp.Instance) []Finding {
	all := a.all
	// "scope\x00name" -> declared world and the function's own compiled id.
	world := map[string]hostWorld{}
	for _, res := range held(in) {
		w := res.str("implements")
		if w == "" {
			w = "handler"
		}
		world[res.scope+"\x00"+res.name] = hostWorld{w, res.id}
	}

	// A use names a function and expects one world of it: path is what was written,
	// own where.
	type use struct{ path, own, wants, where string }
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
					uses = append(uses, use{entryAt(el, "target", "name"), res.scope, res.kind + "-handler", where})
				}
			}
		}
		if n := res.at("authorizer"); n != "" {
			uses = append(uses, use{n, res.scope, authorizerWorld, res.kind + "/" + res.name + " authorizer"})
		}
		if n := res.at("transformer"); n != "" && res.kind == "gateway" {
			uses = append(uses, use{n, res.scope, "gateway-transformer", res.kind + "/" + res.name + " transformer"})
		}
		// A ROUTER ANSWERS WITH A DESTINATION, not a response, so it is built against
		// its own world — and a gateway's is not a proxy's: one is handed a parsed
		// request, the other bytes on a connection.
		if n := res.at("router"); n != "" {
			w := ""
			switch res.kind {
			case "gateway":
				w = "gateway-router"
			case "proxy":
				w = "proxy-router"
			}
			if w != "" {
				uses = append(uses, use{n, res.scope, w, res.kind + "/" + res.name + " router"})
			}
		}
		for i, route := range res.routes() {
			where := fmt.Sprintf("%s/%s route #%d", res.kind, res.name, i+1)
			if entryAt(route, "handler", "kind") == "function" {
				uses = append(uses, use{entryAt(route, "handler", "name"), res.scope, "handler", where})
			}
		}
		// An admission validator: instances/validator is its only use site, and its world
		// is the same whatever holds the instances.
		if n := res.at("instances", "validator"); n != "" {
			uses = append(uses, use{n, res.scope, "instance-validator", res.kind + "/" + res.name + " instances validator"})
		}
	}

	var out []Finding
	for _, u := range uses {
		scope, name := RefPath(u.own, u.path)
		found, known := world[scope+"\x00"+name]
		if !known {
			// A name resolving to nothing compiles clean as an empty field, so it is
			// reported here: the transformer, router or authorizer would never run.
			out = append(out, Finding{Broken, "function", name, scope,
				fmt.Sprintf("is named as a %s by %s, and does not exist", u.wants, u.where),
				"The name is the key of the entry, and a key is not a reference the compiler resolves — so this one names nothing and the step never runs.", ""})
			continue
		}
		if found.w == u.wants {
			continue
		}
		out = append(out, Finding{Broken, "function", name, scope,
			fmt.Sprintf("is used as a %s by %s, and implements %s", u.wants, u.where, found.w),
			"Those are different host interfaces. The function will be handed a world it was not built to read, which compiles clean and fails on live traffic.", found.id})
	}
	return out
}

// hostWorld is a function's declared world and its own compiled id.
type hostWorld struct{ w, id string }

// workflows: what only a workflow can get wrong. A step naming a function that
// does not exist is NOT here — that one is a link in the lowering, and loweredLinks
// reports it generically, with the trail.
type workflows struct{}

func (workflows) Check(a *audit, in []interp.Instance) []Finding {
	all := a.all
	var out []Finding
	for _, res := range held(in) {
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
// way every access entry is: in the namespace it names, from the accessor's own.
func startedBy(all []compiled, target compiled) bool {
	for _, res := range all {
		for label, e := range res.block(target.kind) {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if scope, name := RefPath(res.scope, entryName(label, entry)); scope == target.scope && name == target.name {
				return true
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
// never appears in `all`; and every scope counts, since a chain also passes through
// levels like `workflow/checkout`.
func scopeAllowances(root map[string]any) map[string]scopeAllowance {
	out := map[string]scopeAllowance{"": {topology: stringIn(root, regionsTopology), regions: listAt(root, regionsIn), mesh: boolIn(root, regionsMesh)}}
	for _, s := range interp.Instances(kindRootNode(), root) {
		if s.Container {
			out[strings.TrimPrefix(s.Scope+"/"+s.Name, "/")] = scopeAllowance{parent: s.Scope, kind: s.Kind, name: s.Name, id: s.ID,
				topology: stringIn(s.Fields, regionsTopology), regions: listAt(s.Fields, regionsIn), mesh: boolIn(s.Fields, regionsMesh)}
		}
	}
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

// scopeRegions: a scope narrows the regions it inherits and never widens them, and
// what it resolves to says how it runs in them. All of it spans documents, so only
// the audit sees it. A project with no `regions` anywhere is the zero-config project
// and is not checked.
type scopeRegions struct{}

func (scopeRegions) Check(a *audit, _ []interp.Instance) []Finding {
	root, all, in := a.root, a.all, a.in
	scopes := scopeAllowances(root)
	out := checkEnvironmentRegions(root)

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

type loweringCollisions struct{}

func (loweringCollisions) Check(a *audit, _ []interp.Instance) []Finding {
	root, produced, all := a.root, a.Lowered, a.all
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

// loweredLinks reports a fault inside lowered config against what the author
// wrote: a workflow step naming a missing function leaves a produced queue with
// no consumer, so the finding names the workflow and step, with the lowering
// trail.
type loweredLinks struct{}

func (loweredLinks) Check(a *audit, _ []interp.Instance) []Finding {
	root, all := a.root, a.all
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
			if exists[w.On.Scope+"\x00"+w.On.Kind+"\x00"+w.On.Name] {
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
			kind, label := w.Path[0], w.Path[1]
			path := entryPathOf(d.Writes, kind, label)
			if (path == label && derived[kind+"\x00"+label]) || !isResourceKind(kind) {
				continue
			}
			// the entry says where to look, from the scope the accessor is in
			scope, name := RefPath(accessorScope(d, w), path)
			if exists[scope+"\x00"+kind+"\x00"+name] {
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

// entryPathOf is the path a lowering wrote on an access entry, else its label: the
// writes that make an entry are `<kind>/<label>/ops` and, for a target written
// somewhere else, `<kind>/<label>/name`.
func entryPathOf(writes []interp.Written, kind, label string) string {
	for _, w := range writes {
		if len(w.Path) == 3 && w.Path[0] == kind && w.Path[1] == label && w.Path[2] == accessName {
			return w.Value
		}
	}
	return label
}

// accessorScope is where the resource a write goes into lives.
func accessorScope(d interp.Derived, w interp.Written) string {
	if w.On.Kind == "" {
		return d.Scope
	}
	return w.On.Scope
}

// accessTargets: an access entry has to name something. interp follows an entry
// filed under its target and draws nothing for one that names nothing, so without
// this the entry compiled clean and its relation silently disappeared. A lowered
// entry is loweredLinks', which names the trail.
type accessTargets struct{}

func (accessTargets) Check(a *audit, _ []interp.Instance) []Finding {
	exists := make(map[string]bool, len(a.all))
	held := make(map[string]bool, len(a.all))
	for _, res := range a.all {
		exists[res.kind+"\x00"+res.scope+"\x00"+res.name] = true
		held[res.id] = true
	}
	// An entry a lowering wrote into a resource somebody wrote is the lowering's.
	lowered := map[string]bool{}
	for _, d := range LoweringPlan(a.root) {
		for _, w := range d.Writes {
			if len(w.Path) == 3 && w.Path[2] == accessOps {
				lowered[w.On.Scope+"\x00"+w.On.Kind+"\x00"+w.On.Name+"\x00"+w.Path[0]+"\x00"+w.Path[1]] = true
			}
		}
	}
	var out []Finding
	for _, res := range a.all {
		if a.Lowered.Produced(res.id) {
			continue
		}
		for _, kind := range Kinds() {
			for label, e := range res.block(kind) {
				entry, ok := e.(map[string]any)
				// A container files what it holds under the kind's key too, by id.
				if !ok || held[label] || lowered[res.scope+"\x00"+res.kind+"\x00"+res.name+"\x00"+kind+"\x00"+label] {
					continue
				}
				written := entryName(label, entry)
				if exists[refKey(kind, res.scope, written)] {
					continue
				}
				_, name := RefPath(res.scope, written)
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("reaches the %s %q, which does not exist", kind, written),
					"An access entry names its target by its label, or by `name` when it has one, looked up in this resource's own namespace; a path never walks outward, so one at the project root is written /" + name + ". Naming nothing, it grants nothing and draws no relation.", res.id})
			}
		}
	}
	return out
}

// accessDuplicates: two labels in one access group resolving to the same
// target. Map order is not the author's, so whichever entry's ops are visited
// last would silently win.
type accessDuplicates struct{}

func (accessDuplicates) Check(a *audit, _ []interp.Instance) []Finding {
	all := a.all
	byName := map[string]compiled{}
	for _, res := range all {
		byName[res.kind+"\x00"+res.scope+"\x00"+res.name] = res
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
				to, found := byName[refKey(kind, res.scope, entryName(label, entry))]
				if !found {
					continue // unresolvable is reachable's business, not this one's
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

// typedOps: an entry may only ask for verbs its target's type has. A kind whose
// verbs depend on its type declares the union, because an access block loads before
// its target resolves, so `ops: [query]` on a kv store passes load and is refused
// here, where the target's `type` is known. Lowered entries are checked the same way;
// an entry that resolved to nothing left no edge, and is the reference's to refuse.
type typedOps struct{ types typedVerbs }

// typedVerbs is the table of a kind's types: what one is called where a finding says
// it, and its verbs.
type typedVerbs interface {
	typeOf(name string) (said string, ops Verbs, ok bool)
}

func (t typedOps) Check(a *audit, in []interp.Instance) []Finding {
	targets := map[string]compiled{}
	for _, res := range held(in) {
		targets[res.id] = res
	}

	var out []Finding
	for _, e := range a.Edges {
		target, reached := targets[e.To]
		res, known := a.byID[e.From]
		if !reached || !known || e.Field != "" {
			continue
		}
		// A target whose type did not compile is broken itself, reported against it
		// rather than against everyone who named it.
		said, verbs, ok := t.types.typeOf(target.str("type"))
		if !ok {
			continue
		}
		entry, _ := valueAt(res.fields, append(strings.Split(e.In, "/"), e.Entry)...).(map[string]any)
		for _, op := range ops(entry) {
			if slices.Contains(verbs.Names(), op) {
				continue
			}
			out = append(out, Finding{Broken, res.kind, res.name, res.scope,
				fmt.Sprintf("asks to %s %s/%s, which is a %s and has %s",
					op, target.kind, target.name, said, strings.Join(verbs.Names(), ", ")),
				fmt.Sprintf("A %s's verbs are its TYPE's: %s. Either the op is wrong, or this is the wrong %s to be naming.", target.kind, strings.Join(verbs.Names(), ", "), target.kind),
				res.id})
		}
	}
	// Edges are in the compile's order, so the faults are put in one of their own.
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

// databaseVerbs is the database kind's table of types.
type databaseVerbs struct{}

func (databaseVerbs) typeOf(name string) (string, Verbs, bool) {
	t, ok := databaseTypeOf(name)
	return t.name + " database", t.ops, ok
}

// syncVerbs is the sync kind's table of types.
type syncVerbs struct{}

func (syncVerbs) typeOf(name string) (string, Verbs, bool) {
	ops, ok := SyncTypeOf(name)
	return name, ops, ok
}

// deadLetterIsAQueue: a queue hands what exhausted its attempts to its dead letter, and
// only a queue takes an item. The Ref names the kind, and a sync of any type is one.
type deadLetterIsAQueue struct{}

func (deadLetterIsAQueue) Check(a *audit, in []interp.Instance) []Finding {
	field := engine.FieldName(Key(queueSync, deadLetter))
	queues := map[string]compiled{}
	for _, res := range held(in) {
		queues[res.id] = res
	}

	var out []Finding
	for _, e := range a.Edges {
		queue, holds := queues[e.From]
		target, known := a.byID[e.To]
		if !holds || !known || e.In != "" || e.Field != field {
			continue
		}
		if typ := target.str("type"); typ != queueSync {
			out = append(out, Finding{Broken, queue.kind, queue.name, queue.scope,
				fmt.Sprintf("hands what gives up to %s/%s, which is a %s", target.kind, target.name, typ),
				"A dead letter takes the items that exhausted their attempts, one at a time, and only a queue takes an item. Name a queue.", queue.id})
		}
	}
	return out
}

// statelessMounts: a stateless service's instances are stopped, and more started,
// wherever and whenever the platform needs, so one mounting a filesystem would hand
// state to whichever instance came last. An access entry loads before it is known to
// reach a volume, so the refusal is here.
type statelessMounts struct{}

func (statelessMounts) Check(a *audit, in []interp.Instance) []Finding {
	stateless := map[string]compiled{}
	for _, res := range held(in) {
		if b := boolIn(res.fields, "stateless"); b != nil && *b {
			stateless[res.id] = res
		}
	}

	var out []Finding
	for _, e := range a.Edges {
		svc, holds := stateless[e.From]
		target, known := a.byID[e.To]
		if !holds || !known || e.Field != "" {
			continue
		}
		entry, _ := valueAt(svc.fields, append(strings.Split(e.In, "/"), e.Entry)...).(map[string]any)
		if !mounts(target.kind, ops(entry)) {
			continue
		}
		out = append(out, Finding{Broken, svc.kind, svc.name, svc.scope,
			fmt.Sprintf("is stateless and mounts %s/%s", target.kind, target.name),
			"A stateless service's instances are stopped, and others started on any node, without asking anyone, and a " + target.kind + " is state one owner holds at a time. Drop `stateless`, or keep what it writes somewhere every instance reaches, such as a database or a storage.", svc.id})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].before(out[j]) })
	return out
}

// mounts is whether any of asked is one of kind's verbs that attaches a filesystem.
func mounts(kind string, asked []string) bool {
	return slices.ContainsFunc(OpsOf(kind), func(v Verb) bool { return v.Mounted && slices.Contains(asked, v.Name) })
}

// handlerPorts: only a workload that listens has ports; the schema cannot
// condition the handler's port field on the kind.
type handlerPorts struct{}

func (handlerPorts) Check(a *audit, _ []interp.Instance) []Finding {
	all := a.all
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

// portNames: a port is named, never numbered, so a name nothing declares
// compiles clean and fails only when a connection has nowhere to land. A service's
// probes and deliveries name its own ports; a handler, forward or serve naming a
// service, and a model inferring on one, name that service's.
type portNames struct{}

func (portNames) Check(a *audit, in []interp.Instance) []Finding {
	all := a.all
	byScope := map[string]compiled{}
	byID := map[string]compiled{}
	for _, res := range held(in) {
		byScope[res.scope+"\x00"+res.name] = res
		byID[res.id] = res
	}
	lookup := func(own, path string) (compiled, bool) {
		if svc, ok := byID[path]; ok {
			return svc, true
		}
		scope, name := RefPath(own, path)
		svc, ok := byScope[scope+"\x00"+name]
		return svc, ok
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

		reach := func(path, port string) {
			if path == "" || port == "" {
				return
			}
			if svc, ok := lookup(res.scope, path); ok {
				if _, declared := svc.block("ports")[port]; !declared {
					refuse(res, port, fmt.Sprintf("reaches port %q on service %s", port, svc.name), svc)
				}
			}
		}
		for _, h := range res.handoffs() {
			if h.kind == "service" {
				reach(h.name, h.port)
			}
		}
		if res.at("inference", "kind") == "local" {
			reach(res.at("inference", "local", "name"), res.at("inference", "local", "port"))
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

var (
	recipientRegex = regexp.MustCompile(`^[a-z0-9!#$%&'*+/=?^_{|}~-]+(\.[a-z0-9!#$%&'*+/=?^_{|}~-]+)*$`)
	userRegex      = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
)

func doorsOf() map[string]door {
	return map[string]door{
		"smtp": {"routes", "to", "a recipient", "*", recipientRegex},
		"ssh":  {"routes", "user", "a user", "*", userRegex},
	}
}

// entryAt is a field of a list entry, which nests a block's fields a level down.
func entryAt(el map[string]any, segments ...string) string {
	v, _ := valueAt(el, segments...).(string)
	return v
}

// mailDomains: mail is received only for a domain in one of the project's zones, and
// one domain's mail goes to one place.
type mailDomains struct{}

func (mailDomains) Check(a *audit, in []interp.Instance) []Finding {
	zones := zonesOf(a)
	var out []Finding
	received := map[string]compiled{}
	mail := held(in)
	slices.SortFunc(mail, func(a, b compiled) int { return strings.Compare(a.scope+"/"+a.name, b.scope+"/"+b.name) })
	for _, m := range mail {
		domain := canonicalName(m.str("domain"))
		if !inAnyZone(domain, zones) {
			out = append(out, Finding{Broken, m.kind, m.name, m.scope, fmt.Sprintf("receives mail for %s, which is in no zone of this project", domain),
				"MX for a domain is published by its zone, and the cloud receives mail only for domains proven the project's. Declare the zone, or receive for a domain in one.", m.id})
		}
		if other, ok := received[domain]; ok {
			out = append(out, Finding{Broken, m.kind, m.name, m.scope, fmt.Sprintf("receives mail for %s, as smtp %s does", domain, other.name),
				"One domain's mail goes to one place, or which routes apply would depend on which was read first. Merge their routes into one.", m.id})
			continue
		}
		received[domain] = m
	}
	return out
}

// doorRoutes: what a mail or session door can get wrong. Its entries are a list,
// whose references the compiler keeps as names, so each target is resolved here; the
// list is matched in order, so an entry nothing can reach is refused.
type doorRoutes struct{}

func (doorRoutes) Check(a *audit, in []interp.Instance) []Finding {
	var out []Finding
	refuse := func(res compiled, title, detail string) {
		out = append(out, Finding{Broken, res.kind, res.name, res.scope, title, detail, res.id})
	}
	for _, res := range held(in) {
		d := doorsOf()[res.kind]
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

			target, name := entryAt(el, "target", "kind"), entryAt(el, "target", "name")
			if _, ok := a.Find(target, res.scope, name); !ok {
				refuse(res, fmt.Sprintf("sends %q to %s %s, which this project does not have", match, target, name),
					"Name a resource of the project, in the namespace it lives in.")
			}
			if res.kind == "smtp" && target == "storage" && entryAt(el, "target", "path") == "" {
				refuse(res, fmt.Sprintf("keeps %q in storage %s and says nowhere in it", match, name),
					"A message is kept at the storage path, filled for each one, e.g. \"{domain}/{local}/{date}/{id}.eml\". Write one, with {id} in it.")
			}
		}
	}
	return out
}

// delegatedFills: a resource whose serving block lives in its own repository,
// compiled without that block. A finding rather than a refusal, since a first
// deploy has no artifact yet; never silence, since a fill broken for weeks
// produces the same object. Unlike Resolver's stub, an unwired caller gets the
// finding.
type delegatedFills struct{}

func (delegatedFills) Check(a *audit, _ []interp.Instance) []Finding {
	obj, all := a.Object, a.all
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

// busIsGuarded: a gateway with a route attaching a browser to a bus must name an
// authorizer. An attachment is a standing subscription to an n:n topic, so an
// unguarded one leaves the topic readable by anyone who knows the name. A transformer
// can refuse but is not the policy. The guard is the gateway's (http-authorizer
// world), not the bus's, whose authorizer is asked about a workload caller a browser
// cannot fill.
type busIsGuarded struct{}

func (busIsGuarded) Check(_ *audit, in []interp.Instance) []Finding {
	var out []Finding
	for _, res := range held(in) {
		if res.at("authorizer") != "" {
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

// delegatedZones: whether this cloud is authoritative for a zone is a question tcc
// cannot answer on its own, so it is handed to the caller.
type delegatedZones struct{}

func (delegatedZones) Check(a *audit, in []interp.Instance) []Finding {
	var out []Finding
	for _, res := range held(in) {
		if fqdn := res.str("fqdn"); fqdn != "" {
			if err := a.resolver.ZoneDelegated(fqdn); err != nil {
				out = append(out, Finding{Broken, res.kind, res.name, res.scope,
					fmt.Sprintf("zone %q does not answer here", fqdn),
					err.Error(), res.id})
			}
		}
	}
	return out
}

// pullableImages: whether an image can be pulled is a question tcc cannot answer on
// its own, so it is handed to the caller.
type pullableImages struct{}

func (pullableImages) Check(a *audit, _ []interp.Instance) []Finding {
	var out []Finding
	for _, res := range a.all {
		if image := res.at("source", "image"); image != "" {
			// The pull secret is a reference, `{secret: <id>}`; read as a string it would
			// ask whether the image pulls anonymously.
			if err := a.resolver.ImagePullable(image, res.at("source", "image_pull_secret")); err != nil {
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
		if !IsVerbOf(kind, op) {
			problems = append(problems, fmt.Sprintf(
				"%s lowers into %s and asks for %q on a %s, which does not do that; it has %s",
				w.From, w.Into, op, kind, strings.Join(opNames(kind), ", ")))
		}
	}
	sort.Strings(problems)
	return slices.Compact(problems)
}

// authoredBuiltins: `source: {builtin: …}` names a program the platform
// ships and only a lowering may set it, so the branch is legal exactly where the
// lowering record shows the compiler put it.
type authoredBuiltins struct{}

func (authoredBuiltins) Check(a *audit, _ []interp.Instance) []Finding {
	low, all := a.Lowered, a.all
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

// meshes: a mesh connects a scope's instances, so the scope runs in two regions
// or more.
type meshes struct{}

func (meshes) Check(a *audit, _ []interp.Instance) []Finding {
	root := a.root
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

// replications: a replication copies something its namespace runs in more than
// one region, between regions it runs in, and its namespace has a mesh for the
// copies to travel through. All of
// it spans documents, so only the audit sees it.
type replications struct{}

func (replications) Check(a *audit, in []interp.Instance) []Finding {
	scopes := scopeAllowances(a.root)
	var out []Finding
	for _, res := range held(in) {
		kind := res.at("of", "kind")
		if kind == "" {
			continue
		}
		broken := func(title, detail string) {
			out = append(out, Finding{Broken, res.kind, res.name, res.scope, title, detail, res.id})
		}
		name := res.at("of", "name")
		found, ok := a.Find(kind, res.scope, name)
		target := compiledOf(found)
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
