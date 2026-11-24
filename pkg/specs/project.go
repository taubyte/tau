package specs

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"google.golang.org/protobuf/proto"
)

// Package project reads a compiled project — the bytes manifests holds — and
// answers the one question the runtime asks of it: what is the resource called
// this, and what does it say about itself.
//
// # It reads, and it is the only thing that does
//
//	a user writes the v2 schema
//	  -> tcc COMPILES it
//	    -> the compiled object is published to manifests
//	      -> THIS reads it, per resource, on the request path
//
// A worker, a gateway, a proxy and `tau graph` all need that read, and a second
// implementation of it would be a second opinion about what a compiled project
// means. So it is here once and the consumers are thin.
//
// # Nothing here knows a kind
//
// The core holds no field list. A resource is one message of the compiled
// object, read through the readers generated beside this file from the
// vocabulary, because the vocabulary is pkg/tcc/taubyte/v2/schema's and it
// changes there. A hand-kept reader would be a copy of it that drifts silently.
//
// # The shape it reads, which is tcc's and not this package's
//
// A compiled object is a tau.project.v1.Compiled message, three trees:
//
//	object   the project itself: kinds at the root, namespaces nesting under
//	         `namespace/<id>`, resources keyed by id
//	indexes  a FLAT map, keyed by the whole path
//	         `projects/<pid>/<scope…>/<kind>/<name>/links`, whose value is the
//	         path into `object`
//	lowered  what the compiler produced rather than what was written; already
//	         folded into `object`, and not read here
//
// THE INDEX IS WHY THIS IS CHEAP. Every reference in v2 is by NAME — an edge
// says `cache/orders`, a route says which kind and which name — and a name has
// to become a resource without walking every scope's every group. tcc already
// built that table at compile time, so a lookup here is a map descent and not a
// search.
//
// # Scope resolves outward, and that is the vocabulary's rule
//
// A bare name is looked for in the scope that asked, then in each parent up to
// the project. That is how a namespace inherits its parent's resources without
// restating them, and it is the reason a lookup takes the ASKER's scope rather
// than a fully qualified path.

var (
	ErrNoObject  = errors.New("project: the compiled bytes carry no object")
	ErrNoID      = errors.New("project: the compiled object names no project")
	ErrNotFound  = errors.New("project: no such resource")
	ErrBadIndex  = errors.New("project: an index entry that does not name a resource")
	ErrWrongType = errors.New("project: the value is not of that type")
)

// segments of the compiled object and of an index value. They are tcc's, read
// here rather than guessed: see the package doc.
// THEY ARE READ AND NO LONGER RE-SPELLED. Every one of these was a verbatim
// copy — `object` and `indexes` of constants tcc already exports and calls "a
// contract and not a convention", and the three index words of constants the
// schema keeps private while exporting the encoder that writes between them.
// The comment above them said they were read here rather than guessed; they
// were guessed, correctly, for as long as nobody changed one, and the failure
// would have been an empty index and a node that serves nothing.
const (
	projectsSeg = "projects"
	branchesSeg = "branches"
	linksSeg    = "links"

	hostsSeg     = "hosts"
	generatedSeg = "generated"
)

// namespaceSeg is the one container that produces nothing, which is how a
// lowered scope is told from an authored one. It is a vocabulary word and the
// vocabulary exposes no predicate for it yet — ScopeKindNames() lists the
// scopes and does not say which of them lower.
const namespaceSeg = "namespace"

// Project is a compiled project, ready to be read.
//
// IT IS IMMUTABLE AND SAFE TO SHARE. Manifests names objects by their
// content, so one loaded here is good forever and a caller is meant to hold it
// across requests rather than re-load it per call — which is the whole reason
// manifests hands out a small pointer and a big object separately.
type Project struct {
	id   string
	name string

	root *pb.Root

	// environments is the deployment table, read once. A compiled project is
	// immutable, so a consumer may ask per push without paying for the walk
	// per push.
	environmentsOnce sync.Once
	environments     []schema.Environment

	// located is the index read backwards: a resource id to the address a
	// caller would look it up by. A resolved reference and a reachable name
	// both arrive as ids, and both need the other direction.
	located map[string]where

	zonesOnce sync.Once
	zones     []Zone
	external  []Zone

	// hosts is memoized: a compiled project is immutable, so the walk that
	// produces it runs once however many requests ask.
	hostsOnce sync.Once
	hosts     []Host
	byHost    map[string][]Host

	// index is tcc's flat index with the trailing `links` segment taken off,
	// so a key is exactly `projects/<pid>/<scope…>/<kind>/<name>` and a lookup
	// is one map hit. Listings scan it, which is fine because a listing is a
	// walk of the project and never on the request path.
	index map[string][]string

	// filled is every resource whose delegated block this compile read, by id
	// — the record the compiler writes beside the object. See Filled.
	filled map[string]bool
}

// Load parses the bytes manifests holds.
func Load(compiled []byte) (*Project, error) {
	doc := new(pb.Compiled)
	if err := doc.UnmarshalVT(compiled); err != nil {
		return nil, fmt.Errorf("project: reading the compiled object: %w", err)
	}
	return Of(doc)
}

// Encode is the bytes a compiled object is published as.
//
// DETERMINISTIC, because manifests names an object by its bytes: map entries in
// any other order are another object, and a push that changed nothing would
// move every pointer.
func Encode(doc *pb.Compiled) ([]byte, error) {
	return proto.MarshalOptions{Deterministic: true}.Marshal(doc)
}

// Of reads a compiled object already decoded.
func Of(doc *pb.Compiled) (*Project, error) {
	root := doc.GetObject()
	if root == nil {
		return nil, ErrNoObject
	}
	id := root.GetId()
	if id == "" {
		return nil, ErrNoID
	}
	index := readIndex(doc.GetIndexes())
	return &Project{id: id, name: root.GetName(), root: root, index: index, located: locate(index, id), filled: readFilled(doc.GetMounted())}, nil
}

// readFilled is the compiler's record of the delegated blocks it read.
func readFilled(record map[string]*pb.Fill) map[string]bool {
	if len(record) == 0 {
		return nil
	}
	out := make(map[string]bool, len(record))
	for id := range record {
		out[id] = true
	}
	return out
}

// Filled says the compile read this resource's `source.config` file into it.
//
// A RESOURCE THAT NAMES ONE AND WAS NOT FILLED was compiled with whatever the
// config repository says instead, which is what a first deploy and a broken
// fetch both look like. The compiler reports it; a consumer that serves the
// resource is the one that has to decide what that means.
func (p *Project) Filled(id string) bool { return p.filled[id] }

// readIndex takes the trailing `links` off every key and keeps the values as
// strings. It runs once per object, and an object is content-addressed, so it
// runs once per deploy and never on a request.
func readIndex(flat map[string]*pb.Strings) map[string][]string {
	out := make(map[string][]string, len(flat))
	for key, v := range flat {
		path, ok := strings.CutSuffix(key, "/"+linksSeg)
		if !ok {
			continue
		}
		if links := v.GetValues(); len(links) > 0 {
			out[path] = links
		}
	}
	return out
}

// ID is the project's id, which is what the index is keyed under.
func (p *Project) ID() string { return p.id }

// Name is what the author called it.
func (p *Project) Name() string { return p.name }

// Root is the project's own document, read the way any resource is.
//
// THE PROJECT IS A SCOPE THAT ALSO CARRIES FIELDS, and what it carries is what
// everything under it falls back to — its default placement, its allowance.
// Consumers WALK UP to find those rather than reading a copy, because nothing
// lowers them into the resources: a fact nobody authored is a fact decompile
// cannot give back.
func (p *Project) Root() Resource { return Resource{msg: p.root} }

// Resource resolves a name the way the vocabulary does: in the scope that
// asked, then in each parent.
//
// scope is a chain of namespace NAMES from the project root — the `/shop/eu` an
// author writes, split — and nil is the project itself. The returned id is the
// resource's own, which is what an edge that already resolved carries.
func (p *Project) Resource(scope []string, kind, name string) (Resource, string, error) {
	r, id, _, err := p.Found(scope, kind, name)
	return r, id, err
}

// Found is Resource, and the scope the resource was found in: the one that asked
// or one of its parents, a prefix of scope. An id is derived from the bare name,
// so the id alone does not tell two resources of one name in two namespaces
// apart; the scope does.
func (p *Project) Found(scope []string, kind, name string) (Resource, string, []string, error) {
	if kind == "" || name == "" {
		return Resource{}, "", nil, fmt.Errorf("%w: %s/%s", ErrNotFound, kind, name)
	}

	cursor, err := p.scopeCursor(scope)
	if err != nil {
		return Resource{}, "", nil, err
	}

	// Outward: this scope, then each parent, by dropping the `namespace/<id>`
	// pair the level added. The project's own pair is the first two.
	for {
		if r, id, err := p.at(cursor, kind, name); err == nil {
			return r, id, scope[:max(len(cursor)-2, 0)/2], nil
		} else if !errors.Is(err, ErrNotFound) {
			return Resource{}, "", nil, err
		}
		if len(cursor) < 2 {
			return Resource{}, "", nil, fmt.Errorf("%w: %s/%s", ErrNotFound, kind, name)
		}
		cursor = cursor[:len(cursor)-2]
	}
}

// Namespaces lists the namespace names directly under a scope.
func (p *Project) Namespaces(scope []string) ([]string, error) {
	return p.Names(scope, namespaceSeg)
}

// Kinds lists the kinds that have at least one resource in a scope, and Names
// lists the resources of one kind there. Neither resolves outward: they answer
// "what is declared HERE", which is what a walk of the project wants.
func (p *Project) Kinds(scope []string) ([]string, error) {
	cursor, err := p.scopeCursor(scope)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}
	for _, tail := range p.under(cursor, 2) {
		if kind := tail[0]; kind != namespaceSeg {
			seen[kind] = true
		}
	}

	out := make([]string, 0, len(seen))
	for kind := range seen {
		out = append(out, kind)
	}
	return out, nil
}

// Names lists the resources of one kind declared in a scope.
func (p *Project) Names(scope []string, kind string) ([]string, error) {
	cursor, err := p.scopeCursor(scope)
	if err != nil {
		return nil, err
	}

	var out []string
	for _, tail := range p.under(append(cursor, kind), 1) {
		out = append(out, tail[0])
	}
	return out, nil
}

// under returns the tails of every index key that continues cursor by exactly
// depth more segments.
//
// THE EXACT DEPTH IS WHAT KEEPS A SCOPE ITS OWN. Every namespace under this one
// contributes keys that share this prefix, and a prefix match alone would list
// a child's resources as if they were declared here.
func (p *Project) under(cursor []string, depth int) [][]string {
	prefix := strings.Join(cursor, "/") + "/"

	var out [][]string
	for key := range p.index {
		rest, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		if tail := strings.Split(rest, "/"); len(tail) == depth {
			out = append(out, tail)
		}
	}
	return out
}

// scopeCursor turns a chain of namespace names into the index path that scope
// sits at: `projects/<pid>/namespace/<id>/namespace/<id>…`.
//
// IT GOES THROUGH THE INDEX RATHER THAN THE OBJECT, because the object is keyed
// by id and the caller has names. That is exactly what the index is for, and
// doing it any other way would mean scanning every namespace for its `name`.
// scopeCursor turns a chain of scope NAMES into the index segments they are
// keyed by.
//
// A SCOPE IS NOT ALWAYS A NAMESPACE. Every level of the index is
// `<scope-kind>/<id>`, and the scope-kind is `namespace` only for a namespace:
// a kind that LOWERS becomes a container of its own, so a workflow's produced
// queues live under `workflow/<id>/queue/<name>`. Assuming the literal
// `namespace` here is what made every resource a lowering produced — every
// workflow step's queue and driver, every agent's loop and memory —
// unreachable from the read path while the compiler emitted them correctly.
func (p *Project) scopeCursor(scope []string) ([]string, error) {
	cursor := make([]string, 2, 2+2*len(scope))
	cursor[0], cursor[1] = projectsSeg, p.id
	for _, name := range scope {
		kind, id, ok := p.scopeAt(cursor, name)
		if !ok {
			return nil, fmt.Errorf("%w: scope %q", ErrNotFound, strings.Join(scope, "/"))
		}
		if id == "" {
			return nil, fmt.Errorf("%w: scope %q", ErrBadIndex, name)
		}
		cursor = append(cursor, kind, id)
	}
	return cursor, nil
}

// scopeAt is the scope one name refers to at this cursor: which kind of
// container it is, and its id.
//
// THE NAMESPACE IS TRIED FIRST and the rest in a fixed order, so a project with
// a namespace and a workflow of one name resolves the same way on every node.
// The compiler refuses that collision; the order is here so that a compiled
// object which somehow carries one is not resolved by a map walk.
func (p *Project) scopeAt(cursor []string, name string) (kind, id string, ok bool) {
	var buf [256]byte
	for _, candidate := range scopeKinds() {
		links := p.index[string(appendKey(buf[:0], cursor, candidate, name))]
		if len(links) == 0 {
			continue
		}
		return candidate, lastSegment(links[len(links)-1]), true
	}
	return "", "", false
}

// scopeKinds is every kind that may be a scope, the namespace first.
//
// It is read off the vocabulary rather than listed here, so a kind that gains a
// lowering becomes addressable without a second edit — which is the failure
// this function exists because of.
// scopeKinds is every kind that may be a scope, the namespace first — baked
// from the vocabulary at generation rather than asked for at runtime.
func scopeKinds() []string {
	return []string{"namespace", "agent", "website", "workflow"}
}

// Scopes are the names of every scope container directly under one scope,
// whatever KIND of container each is.
//
// IT IS NOT Namespaces. A walk of the whole project — what should this node be
// draining, what should it be firing — has to descend into a workflow's own
// scope as readily as into a namespace, and one that asked only for namespaces
// walked past every resource a lowering produced.
func (p *Project) Scopes(scope []string) ([]string, error) {
	cursor, err := p.scopeCursor(scope)
	if err != nil {
		return nil, err
	}

	var out []string
	for _, kind := range scopeKinds() {
		for _, tail := range p.under(append(append([]string{}, cursor...), kind), 1) {
			out = append(out, tail[0])
		}
	}
	sort.Strings(out)
	return out, nil
}

// at reads one resource at exactly this scope, with no outward walk.
func (p *Project) at(cursor []string, kind, name string) (Resource, string, error) {
	var buf [256]byte
	links := p.index[string(appendKey(buf[:0], cursor, kind, name))]
	if len(links) == 0 {
		return Resource{}, "", notFound{kind: kind, name: name}
	}

	// The bucket accumulates one entry per publish and the current one is the
	// last written. Taking the first would serve whatever was published first
	// and never move again.
	return p.targetOf(links[len(links)-1])
}

// appendKey is cursor, kind and name joined by "/", as the index keys them.
func appendKey(b []byte, cursor []string, kind, name string) []byte {
	for _, c := range cursor {
		b = append(b, c...)
		b = append(b, '/')
	}
	b = append(b, kind...)
	b = append(b, '/')
	return append(b, name...)
}

// notFound is ErrNotFound naming what was asked for, formatted only when read.
type notFound struct{ kind, name string }

func (e notFound) Error() string { return ErrNotFound.Error() + ": " + e.kind + "/" + e.name }

func (e notFound) Unwrap() error { return ErrNotFound }

// targetOf strips `branches/<branch>/projects/<pid>/` off an index value and walks
// what is left into the object, answering the resource and its id.
//
// THE BRANCH IS ONE SEGMENT WHATEVER IT IS. tcc percent-encodes it for exactly
// this reason (schema/index.go): `release/1.2` joined raw would turn one
// segment into two and every path after it would be off by one — silently, in
// the direction of the wrong resource.
func (p *Project) targetOf(target string) (Resource, string, error) {
	rest := target
	var seg [4]string
	for i := range seg {
		var found bool
		seg[i], rest, found = strings.Cut(rest, "/")
		if !found {
			return Resource{}, "", fmt.Errorf("%w: %q", ErrBadIndex, target)
		}
	}
	if seg[0] != branchesSeg || seg[2] != projectsSeg {
		return Resource{}, "", fmt.Errorf("%w: %q", ErrBadIndex, target)
	}

	// THE REST IS kind/id PAIRS, each a resource the one before holds.
	var cur proto.Message = p.root
	var kind, step string
	for rest != "" && cur != nil {
		kind, rest, _ = strings.Cut(rest, "/")
		step, rest, _ = strings.Cut(rest, "/")
		cur = childOf(cur, kind, step)
	}
	if cur == nil || step == "" {
		return Resource{}, "", fmt.Errorf("%w: %s names nothing in the object", ErrBadIndex, target)
	}
	return Resource{msg: cur}, step, nil
}

func lastSegment(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[i+1:]
	}
	return path
}

// Resource is one compiled resource: whatever the vocabulary put in it, read
// through the generated readers. The zero Resource is none, and reads as the
// zero value of every reader.
type Resource struct {
	msg proto.Message
}

// Message is the resource's compiled message.
func (r Resource) Message() proto.Message { return r.msg }

// Exists says the resource is one.
func (r Resource) Exists() bool { return r.msg != nil }

// access.go reads a resource's access block: what it declared it may reach, and
// what it asked to do to it.
//
// # It is the grant, and there is no second one
//
// A workload reaches a cache, a database or a storage because its own document
// says so. Nothing at run time widens that — no node setting, no policy file —
// so "what can this function touch" is answerable by reading the repository,
// which is the property the whole access block exists to have.
//
// # Telling a grant from a lowered child
//
// The compiled resource keys these blocks by KIND, and the same map also holds
// resources LOWERED into this one — an agent's own memory database, a worker
// pool's function — keyed by their id rather than by a label. The two are told
// apart by `ops`, which the vocabulary makes Required on an access entry and
// which no resource kind declares. See the schema's accessGroups.

// Reach is one entry: a target this resource may touch, and the verbs it asked
// for.
type Reach struct {
	// Kind is the vocabulary's kind name — "cache", "database", "storage".
	Kind string

	// Label is the key the author wrote. It is the target's name unless Name
	// says otherwise, and it is what a guest passes at run time.
	Label string

	// Name is the target's real name when it differs from the label — needed
	// only to reach two resources that share a name in different namespaces.
	Name string

	// Namespace is where it lives: "/billing" from the project root, "eu"
	// relative to the asker, or empty for the asker's own scope and then its
	// parents.
	Namespace string

	// Ops are the verbs asked for, sorted.
	Ops []string

	// Timeout bounds one operation on it. Zero means the caller's own.
	Timeout time.Duration

	// Path is where a mounted filesystem appears inside the workload. It is on
	// the ENTRY and not on the target because it is per use: two workloads
	// mounting one volume can put it in different places, which is what
	// mountAttributes exists for.
	Path string

	// DeliverPort and DeliverPath are where the platform POSTS an item for a
	// verb the platform delivers — a queue's `receive`, a stream's `subscribe`.
	//
	// ON THE ENTRY FOR THE SAME REASON Path IS: one container can consume two
	// queues on two paths, and the entry is where that is already written. A
	// WASM consumer needs neither — it is dispatched and has no port — so both
	// are ordinarily empty and the platform calls the workload's entrypoint.
	DeliverPort string
	DeliverPath string

	// Tools narrows an entry on a catalogue to the tools named, and is empty for
	// every tool it offers. Carried so the runtime can apply it or refuse it; it
	// is never dropped here, because dropped it widens the grant to everything.
	Tools []string
}

// Target is the target's own name, which is the label unless the entry said
// otherwise — the only way to reach two resources that share a name in
// different namespaces.
func (r Reach) Target() string { return r.target() }

// target is the name to look the reach up under.
func (r Reach) target() string {
	if r.Name != "" {
		return r.Name
	}
	return r.Label
}

// Reaches are the access entries of one kind, sorted by label.
//
// A kind with no block is an empty slice and not an error: most resources
// reach nothing. AN ENTRY WITHOUT `ops` IS NOT A GRANT: it is a resource lowered
// into this one, and reads as none. Which field is `ops` came off the vocabulary
// when the readers were generated (schema.AccessEntryShape), so a rename there is
// a regeneration and not every workload silently reaching nothing.
func (r Resource) Reaches(kind string) []Reach {
	out := reachesOf(r.msg, kind)
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b Reach) int { return strings.Compare(a.Label, b.Label) })
	return out
}

// Reached resolves one entry to the resource it names.
//
// asker is the scope of the resource that declared it, which is what makes an
// omitted namespace mean "mine, then my parents" — Resource already walks
// outward, so an empty namespace is simply the asker's own scope handed
// through.
func (p *Project) Reached(asker []string, reach Reach) (Resource, string, error) {
	resource, id, err := p.Resource(scopeOf(asker, reach.Namespace), reach.Kind, reach.target())
	if err != nil {
		return Resource{}, "", fmt.Errorf("%s %q: %w", reach.Kind, reach.Label, err)
	}
	return resource, id, nil
}

// ScopeOf turns a declared namespace into the chain Resource wants, from the
// scope of whoever declared it.
//
// EXPORTED BECAUSE THE ACCESS BLOCK IS NOT THE ONLY PLACE A NAMESPACE IS
// WRITTEN. A gateway route's handler names one, and a cron's target names one,
// and each of them was resolving it with a copy of half this rule — an absolute
// path handled and a relative one silently read as absolute. Direction is the
// whole claim, so it is stated once.
func ScopeOf(asker []string, namespace string) []string { return scopeOf(asker, namespace) }

// NamespaceOf is a resolved scope and a name written back as the absolute
// namespace the grammar reads — "/billing/ledger", leading slash and all.
//
// IT IS ScopeOf READ BACKWARDS, and it is here for the same reason: a consumer
// holding a scope chain and wanting the path an author would have typed was
// joining it by hand, and a hand-joined path that forgets the leading slash is
// a RELATIVE one — the exact confusion ScopeOf exists to state once.
func NamespaceOf(scope []string, name string) string {
	return "/" + strings.Join(append(append([]string{}, scope...), name), "/")
}

// scopeOf turns a declared namespace into the chain Resource wants.
//
// AN ABSOLUTE NAMESPACE IGNORES THE ASKER ENTIRELY, which is the whole reason
// the leading "/" is in the grammar: a resource in /shop naming
// "/billing/ledger" means that one and not "/shop/billing/ledger".
func scopeOf(asker []string, namespace string) []string {
	if namespace == "" {
		return asker
	}

	if strings.HasPrefix(namespace, "/") {
		return segments(strings.TrimPrefix(namespace, "/"))
	}
	return append(append([]string{}, asker...), segments(namespace)...)
}

func segments(path string) []string {
	var out []string
	for _, segment := range strings.Split(path, "/") {
		if segment != "" {
			out = append(out, segment)
		}
	}
	return out
}

// environments.go answers "which deployments does this branch feed" from what
// manifests published, with no trip back to git.
//
// THAT IS WHAT MAKES A CODE PUSH BUILDABLE. A push to a code repository knows a
// project and a branch and nothing else; everything it needs to decide what to
// build for is already in the object the config repository's deploy left
// behind, because the environment table survives the compile.

// Environments is the deployment table this project declares, sorted by name,
// each parent's shadows nested inside it.
//
// A project that declares none has exactly one deployment and no name for it
// here, so this is empty — inventing one would be this package naming a
// deployment the author did not.
func (p *Project) Environments() []schema.Environment {
	p.environmentsOnce.Do(func() {
		for name, e := range rootEnvironments(p.root) {
			env := schema.Environment{Name: name, Branches: e.Branches, Regions: e.Regions}
			for shadow, s := range e.Shadows {
				env.Shadows = append(env.Shadows, schema.Environment{Name: shadow, Branches: s.Branches, Of: name})
			}
			sort.Slice(env.Shadows, func(i, j int) bool { return env.Shadows[i].Name < env.Shadows[j].Name })
			p.environments = append(p.environments, env)
		}
		sort.Slice(p.environments, func(i, j int) bool { return p.environments[i].Name < p.environments[j].Name })
	})
	return p.environments
}

// Deployments is every environment a pushed branch feeds, shadows included.
//
// ONE BRANCH FEEDS SEVERAL: `main` feeds production AND the shadow written
// inside it, because a shadow is its own release over its parent's state. A
// caller that took the first match would silently stop building one of them.
func (p *Project) Deployments(branch string) []string {
	return schema.DeploymentNames(p.Environments(), branch)
}

// hosts.go answers "what names does this project answer on", which is the
// question a gateway asks before it can route anything.
//
// THE NAME ITSELF IS COMPUTED BY THE VOCABULARY, not here. A name is either the
// one the cloud generates for a resource, from the label its id hashes to
// (schema.GeneratedLabel), or one a zone injects onto it, under the zone's apex.
// schema.ReachableNames is where they are put together. A second assembly here
// would agree with that one by coincidence, and diverge on the first edit to
// either.
//
// THE REST OF A GENERATED NAME IS NOT HERE. The project's, environment's and
// org's names and the cloud's zone are not in the config, so a generated host
// carries its label and the deploy, which knows them, completes it: see Place.

// Host is one name a project answers on, and what answers it.
type Host struct {
	// Fqdn is the complete name when the zone is one the project declares, and
	// the resource's label alone when the name is generated: see Place.
	Fqdn string

	// Generated says the name is the cloud's, completed by Place.Name.
	Generated bool

	// External says another provider answers for the name's zone: the project
	// answers on it, and this cloud publishes nothing for it.
	External bool

	// Srv is the service label the zone publishes an SRV record under beside this
	// name, e.g. "postgres"; empty for a generated name or an entry naming none.
	Srv string

	// Kind, Scope and Name address the resource that answers, in the form
	// Resource takes — so a gateway that matched a name can look up what it
	// matched without holding an id.
	Kind  string
	Scope []string
	Name  string
}

// Place is where a deployment's generated names sit in a cloud:
//
//	<label>.<project>.<environment>.<org>.<region>.<cloud>
//
// The region is left out for a cloud with no regions. Each part is one DNS label in
// lower case, as the schema and auth hold every one of these names to.
type Place struct {
	Project, Environment, Org, Region, Cloud string
}

// Name is the complete generated name of the resource labelled label. Empty when
// the cloud has no zone, or a part is missing or is not one DNS label.
func (p Place) Name(label string) string {
	parts := []string{label, p.Project, p.Environment, p.Org}
	if p.Region != "" && p.Region != schema.DefaultRegion {
		parts = append(parts, p.Region)
	}
	for _, part := range parts {
		if !schema.IsDNSLabelString(part) {
			return ""
		}
	}
	cloud := strings.ToLower(strings.TrimSuffix(p.Cloud, "."))
	if cloud == "" {
		return ""
	}
	return strings.Join(append(parts, cloud), ".")
}

// In is the complete name in place: Fqdn, or for a generated name place's
// completion of it.
func (h Host) In(place Place) string {
	if !h.Generated {
		return h.Fqdn
	}
	return place.Name(h.Fqdn)
}

// Among is the complete name among the names a deployment was published with, in a
// cloud whose zone is cloud: Fqdn, or for a generated name the one its label begins
// under that zone. Empty when the publisher completed none.
func (h Host) Among(hosts []string, cloud string) string {
	if !h.Generated {
		return h.Fqdn
	}
	zone := "." + strings.ToLower(strings.TrimSuffix(cloud, "."))
	if zone == "." {
		return ""
	}
	for _, name := range hosts {
		if strings.HasPrefix(name, h.Fqdn+".") && strings.HasSuffix(name, zone) {
			return name
		}
	}
	return ""
}

// Address is where a resource is, in the terms Resource takes. It is here
// rather than in a consumer because a worker and a gateway both name one, and
// two spellings of the same five fields is where a caller starts converting
// between them.
type Address struct {
	Project     string
	Environment string

	// Scope is the chain of namespace names from the project root. It is the
	// ASKER's scope: a name resolves there first and then in each parent.
	Scope []string

	Kind string
	Name string
}

// Handle is how a resolved resource is named to whatever backs its kind: the
// deployment it belongs to, then the resource's own id.
//
// IT IS HERE FOR THE REASON Address IS, and the case that forced it is a bus. A
// worker builds one when it composes a workload's grants, and a gateway builds
// one when it attaches a browser — and the two have to be the SAME STRING or a
// browser and a workload publishing to what the author wrote as one bus never
// meet. Two spellings agree by coincidence and diverge on the first edit to
// either.
//
// The id and not the label, because a label is scoped: three namespaces can
// each hold a `chat`.
func Handle(project, environment, id string) string {
	return strings.Join([]string{project, environment, id}, "/")
}

// SplitHandle is Handle read backwards: the deployment a resolved resource
// belongs to, and the resource's own id.
//
// IT IS HERE BECAUSE THE WRITER IS. Every consumer of a handle has to take it
// apart again — a node deciding who may open an instance, a service opening the
// engine a grant names — and each of them was doing it with its own SplitN and
// its own idea of what a short handle means. Two spellings of one format agree
// by coincidence and diverge on the first edit to either, which is the argument
// Handle already makes.
//
// A SHORT HANDLE ANSWERS EMPTY RATHER THAN REFUSING, and the caller decides what
// that means: a name that resolves to nothing is a bug to report where it can be
// named, and reporting it here would be reporting it three layers from whoever
// can say which resource it was.
func SplitHandle(handle string) (project, environment, id string) {
	parts := strings.SplitN(handle, "/", 3)
	for len(parts) < 3 {
		parts = append(parts, "")
	}
	return parts[0], parts[1], parts[2]
}

// Declared is every resource of one kind, each as its scope chain joined with its
// name ("shop/eu/inbound"), sorted.
func (p *Project) Declared(kind string) []string {
	var out []string
	for _, where := range p.located {
		if where.kind == kind {
			out = append(out, strings.Join(append(append([]string{}, where.scope...), where.name), "/"))
		}
	}
	sort.Strings(out)
	return out
}

// Locate is where a resource id lives: its kind, the scope chain it is in, and
// its name.
//
// IT IS THE INDEX READ BACKWARDS, which the package already builds for its own
// hosts walk. A consumer holding an ID — a resolved reference, a lowering's
// produced scope — needs the other direction, and working it out by walking
// every scope is the search the index exists to avoid.
func (p *Project) Locate(id string) (kind string, scope []string, name string, ok bool) {
	where, held := p.located[id]
	if !held {
		return "", nil, "", false
	}
	return where.kind, where.scope, where.name, true
}

// Hosts is every name this project answers on, sorted.
//
// It is read off the compile's host index, once: the result is memoized because
// a compiled project is immutable, so a consumer may call it per request.
func (p *Project) Hosts() []Host {
	p.hostsOnce.Do(func() { p.hosts, p.byHost = p.walkHosts() })
	return p.hosts
}

// At is every host entry answering on one name.
//
// IT RETURNS A LIST because several zones can reach one resource at the same
// name, each entry its own host. The compile refuses a name pointed at two
// resources, so every entry is the same one.
func (p *Project) At(name string) []Host {
	p.Hosts()
	return p.byHost[strings.ToLower(name)]
}

func (p *Project) walkHosts() ([]Host, map[string][]Host) {
	var out []Host
	for key, links := range p.index {
		family, rest, _ := strings.Cut(key, "/")
		pid, name, ok := strings.Cut(rest, "/")
		if !ok || pid != p.id || strings.Contains(name, "/") {
			continue
		}
		switch family {
		case generatedSeg:
			for _, link := range links {
				if w, ok := p.located[lastSegment(link)]; ok {
					out = append(out, Host{Fqdn: name, Generated: true, Kind: w.kind, Scope: w.scope, Name: w.name})
				}
			}
		case hostsSeg:
			out = append(out, p.injected(schema.ReverseName(name), links)...)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Fqdn != out[j].Fqdn {
			return out[i].Fqdn < out[j].Fqdn
		}
		return out[i].Name < out[j].Name
	})

	by := map[string][]Host{}
	for _, h := range out {
		key := strings.ToLower(h.Fqdn)
		by[key] = append(by[key], h)
	}
	return out, by
}

// injected is a zone's name read off its index entry: the resource answering, once
// for each zone injecting it.
func (p *Project) injected(fqdn string, links []string) []Host {
	var answering where
	var zones []where
	for _, link := range links {
		w, ok := p.located[lastSegment(link)]
		switch {
		case !ok:
		case w.kind == zoneKind:
			zones = append(zones, w)
		default:
			answering = w
		}
	}
	if answering.kind == "" {
		return nil
	}

	out := make([]Host, 0, len(zones))
	for _, z := range zones {
		zone, _, err := p.Resource(z.scope, z.kind, z.name)
		if err != nil {
			continue
		}
		z := ReadZone(zone)
		var srv string
		for _, e := range z.Inject {
			if schema.Injects(z.Fqdn, e.Name, fqdn) {
				srv = e.Srv
				break
			}
		}
		out = append(out, Host{Fqdn: fqdn, External: z.Type == ZoneTypeExternal, Srv: srv, Kind: answering.kind, Scope: answering.scope, Name: answering.name})
	}
	return out
}

// where is a resource's address in the terms Resource takes.
type where struct {
	kind  string
	scope []string
	name  string
}

// locate builds the id -> address map from the index.
//
// IT IS THE INDEX READ BACKWARDS. The index answers "what id is this name", and
// a consumer holding an id — a resolved reference, a reachable name — needs the
// other direction. Both come out of the same table, so they cannot disagree.
func locate(index map[string][]string, projectID string) map[string]where {
	scopes := map[string]bool{}
	for _, kind := range scopeKinds() {
		scopes[kind] = true
	}

	// scope ids to their names first, so a scope can be reported the way an
	// author writes it rather than as a chain of ids.
	//
	// EVERY KIND THAT IS A SCOPE, not only `namespace`: a workflow is a
	// container of the queues and drivers it lowered to, and reading only
	// namespaces here reported every one of them as sitting at the project
	// root — under the keys the root's own resources use.
	names := map[string]string{}
	for key, links := range index {
		seg := strings.Split(key, "/")
		if len(seg) < 2 || !scopes[seg[len(seg)-2]] {
			continue
		}
		names[lastSegment(links[len(links)-1])] = seg[len(seg)-1]
	}

	prefix := projectsSeg + "/" + projectID + "/"

	out := map[string]where{}
	for key, links := range index {
		rest, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		seg := strings.Split(rest, "/")
		if len(seg) < 2 || len(seg)%2 != 0 {
			continue
		}

		w := where{kind: seg[len(seg)-2], name: seg[len(seg)-1]}
		for i := 0; i+1 < len(seg)-2; i += 2 {
			if !scopes[seg[i]] {
				break
			}
			w.scope = append(w.scope, names[seg[i+1]])
		}
		out[lastSegment(links[len(links)-1])] = w
	}
	return out
}

// Zone is one DNS zone a project claims authority over.
//
// IT IS NOT A Host, and the difference is which way the name points. A Host is
// a name a RESOURCE answers at — a gateway's, a proxy's — generated, or injected
// by a zone. A zone's own fqdn is the other end of that: the apex this project is
// authoritative for, under which those names live and under which an author may
// write records of their own.
//
// So it is a separate walk rather than another arm of the hosts one: a zone
// answers on no name of its own, it is the name.

// Zones is every zone this project is authoritative for, sorted by apex.
//
// It is memoized for the reason Hosts is: a compiled project is immutable, so a
// consumer answering a query per request should not pay for the walk per
// request.
func (p *Project) Zones() []Zone {
	p.zonesOnce.Do(func() { p.zones, p.external = p.walkZones() })
	return p.zones
}

// ExternalZones is every zone another provider answers for, sorted by apex: the
// cloud serves the names it injects and publishes none of them.
func (p *Project) ExternalZones() []Zone {
	p.Zones()
	return p.external
}

func (p *Project) walkZones() (hosted, external []Zone) {

	for _, where := range p.located {
		if where.kind != zoneKind {
			continue
		}
		r, _, err := p.Resource(where.scope, zoneKind, where.name)
		if err != nil {
			continue
		}

		// THE FIELDS COME OFF THE GENERATED READER. There was a hand-written
		// Zone here with an Fqdn and a Records on it, which is the zone kind
		// written out a second time — and the kind is declared, so ReadZone
		// knows both. What is left for this walk is the half the vocabulary
		// does not answer: WHICH zones this project has, which is the index's.
		zone := ReadZone(r)

		// A TRAILING DOT AND A CASE ARE THE SAME APEX, normalised here rather
		// than at every caller.
		zone.Fqdn = strings.ToLower(strings.TrimSuffix(zone.Fqdn, "."))
		switch {
		case zone.Fqdn == "":
			// A ZONE WITH NO APEX IS AUTHORITATIVE FOR NOTHING. The vocabulary
			// requires the field; a compiled object that lost it would
			// otherwise claim every name at once.
		case zone.Type == ZoneTypeExternal:
			external = append(external, zone)
		default:
			hosted = append(hosted, zone)
		}
	}

	for _, zones := range [][]Zone{hosted, external} {
		sort.Slice(zones, func(i, j int) bool { return zones[i].Fqdn < zones[j].Fqdn })
	}
	return hosted, external
}

const zoneKind = "zone"

// CertificateFor is the certificate a name is served with, and its id: the
// project's certificate covering the name most exactly. Nothing names one, so its
// names are the whole of what it serves; the audit refuses two covering a name
// equally, and the lower id answers if a compiled object holds them anyway.
func (p *Project) CertificateFor(name string) (Certificate, string, bool) {
	var best Certificate
	bestID, top := "", 0
	for id, where := range p.located {
		if where.kind != certificateKind {
			continue
		}
		r, _, err := p.Resource(where.scope, certificateKind, where.name)
		if err != nil {
			continue
		}
		c := ReadCertificate(r)
		if k := schema.Coverage(c.Names, name); k > top || k > 0 && k == top && id < bestID {
			best, bestID, top = c, id, k
		}
	}
	return best, bestID, top > 0
}

const certificateKind = "certificate"

// source.go answers the two questions a build asks of a compiled project:
// where does this resource's content come from, and how is it made.
//
// THEY ARE READ RATHER THAN GUESSED. A resource's `source` is an Either — a
// bare path, a git repository, a component, an image, a builtin — and its
// `build` is another one. The compiler flattens both to a `kind` beside the
// branch's own fields, so reading them is a switch on that key and never a
// test for which fields happen to be present.

// Source kinds, as the compiler spells them. A bare path has no kind: it is a
// string where the others are objects.
const (
	SourcePath    = ""
	SourceGit     = "git"
	SourceImage   = "image"
	SourceBuiltin = "builtin"
)

// Source is where a resource's content comes from.
type Source struct {
	// Declared says the author wrote a source at all.
	//
	// IT IS NOT DERIVABLE FROM THE OTHER FIELDS. A bare path is the common
	// case and is written as a plain string, so a resource that declares NO
	// source reads as a path of "" — which is indistinguishable from a
	// resource whose source is the repository root, and that is a real thing
	// to write. Without this, every resource in a project that happened to
	// carry a build stanza and no source would be built from the checkout
	// root.
	Declared bool

	// Kind is one of the Source* constants. Empty means a path in the
	// project's own code repository, which is the common case and the reason
	// the vocabulary lets it be written as a bare string.
	Kind string

	// Path is the location within whichever repository applies. Empty is that
	// repository's root.
	Path string

	// Git is a clone URL, and it is the whole of what names the forge. There
	// is no provider field: the URL carries the host, so GitLab, Gitea,
	// Codeberg and an internal mirror are values rather than schema edits.
	Git    string
	Branch string

	// Image is a reference pulled rather than built.
	Image string

	// Config is the file in that repository the resource's serving block is
	// delegated to, or "". See Project.Filled for whether it was read.
	Config string
}

// Built reports whether this source is something this platform makes. An image
// is pulled and a builtin is already here.
func (s Source) Built() bool {
	return s.Declared && (s.Kind == SourcePath || s.Kind == SourceGit)
}

// Source reads a resource's source block.
func (r Resource) Source() Source {
	b := ReadSourceBlock(r)
	if !b.Declared {
		return Source{}
	}
	// A BARE PATH IS A STRING WHERE THE OTHERS ARE OBJECTS, which is the
	// vocabulary letting the common case be written the short way.
	if b.Source != "" {
		return Source{Declared: true, Path: b.Source}
	}
	return Source{
		Declared: true,
		Kind:     b.SourceKind,
		Path:     b.SourcePath,
		Git:      b.SourceGit,
		Branch:   b.SourceBranch,
		Image:    b.SourceImage,
		Config:   b.SourceConfig,
	}
}

// Variable is one of a resource's declared values: a workload's, read when it
// starts, or a package's, read by its build.
type Variable struct {
	Name  string
	Value string
}

// Variables are a resource's declared environment, sorted by name.
func (r Resource) Variables() []Variable {
	declared := ReadWorkloadBlock(r).Variables
	if len(declared) == 0 {
		return nil
	}
	out := make([]Variable, 0, len(declared))
	for name, v := range declared {
		out = append(out, Variable{Name: name, Value: v.Value})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Buildable is one package this project makes from source.
type Buildable struct {
	// Scope and Name address it, in the form Resource takes.
	Scope []string
	Name  string

	// ID is the package's own id, which is what its artifact is filed under.
	ID string

	Source  Source
	Package Package

	// Variables are the package's values, which its build reads.
	Variables []Variable
}

// Buildables is every package this project makes from source, in a stable order.
// A package is the only kind that builds.
//
// IT IS THE WHOLE PROJECT AND NOT ONE REPOSITORY'S WORTH, because which
// repository a package belongs to is only half in the config: one whose source is
// a bare path belongs to the project's own code repository, and what that
// repository IS lives in auth. The caller has that and filters; this reads what
// the config says.
//
// A package whose source is not built here — an image, a builtin — is not here.
// Neither is one with a source and no build: nothing says how to make it, and
// guessing would be this package inventing a toolchain.
func (p *Project) Buildables() []Buildable {
	out := make([]Buildable, 0, len(p.located))

	for id, at := range p.located {
		if at.kind != KindPackage {
			continue
		}
		// THE ADDRESS IS A SCOPE AND `at` TAKES A CURSOR. Handing it the scope
		// directly reads the project root for every resource, whatever
		// namespace it is actually in — which finds a resource of that name if
		// one happens to sit at the root and an empty one otherwise.
		cursor, err := p.scopeCursor(at.scope)
		if err != nil {
			continue
		}
		r, _, err := p.at(cursor, at.kind, at.name)
		if err != nil {
			continue
		}

		source, pkg := r.Source(), ReadPackage(r)
		if !source.Built() || !pkg.Build.Declared {
			continue
		}

		out = append(out, Buildable{
			Scope:     at.scope,
			Name:      at.name,
			ID:        id,
			Source:    source,
			Package:   pkg,
			Variables: r.Variables(),
		})
	}

	// SORTED, because the source is a map and a build order that changed
	// between two pushes of the same commit is one nobody can read a log of.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return strings.Join(out[i].Scope, "/") < strings.Join(out[j].Scope, "/")
	})
	return out
}
