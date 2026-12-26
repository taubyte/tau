package client

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	manifestsv1 "github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1"
)

// ObjectID is the content address of a compiled project: the hex sha256 of its
// bytes.
type ObjectID string

// IDOf is the content address of these bytes.
func IDOf(compiled []byte) ObjectID {
	sum := sha256.Sum256(compiled)
	return ObjectID(hex.EncodeToString(sum[:]))
}

// Pointer is what one environment of one project currently runs.
type Pointer struct {
	// Object is the compiled project in force.
	Object ObjectID

	// Revision is the deploy counter. It only ever increases.
	Revision uint64

	// Hosts are the names the reader's destination answers on at this revision, as
	// the publisher spelled them: a generated one is complete only there.
	Hosts []string

	// Builds is the commit each resource the platform builds runs at this revision,
	// by resource id. The project, the environment, a resource and its commit name the
	// artifact the registry keeps, so a holder of the pointer names it without asking
	// anyone.
	Builds map[string]string
}

// Address is the object the pointer names.
func (p Pointer) Address() ObjectID { return p.Object }

// Deployment is a project and one of its environments, the pair a pointer is
// resolved by. A type, so nobody has to split a joined string.
type Deployment struct {
	Project     string
	Environment string
}

// String is "project/environment", for a log line and for a name a human types.
// Nothing parses it back.
func (d Deployment) String() string { return d.Project + "/" + d.Environment }

// Compare orders deployments by project, then environment.
func (d Deployment) Compare(o Deployment) int {
	return cmp.Or(strings.Compare(d.Project, o.Project), strings.Compare(d.Environment, o.Environment))
}

// Publication is one publish.
type Publication struct {
	Project     string
	Environment string
	Revision    uint64

	// Compiled is tcc's output, opaque here.
	Compiled []byte

	// Hosts are the fully-qualified names this environment answers on. Manifests
	// does not derive them: that needs the vocabulary and the cloud's fqdn.
	Hosts []string

	// Views is the object each destination holds of this revision, opaque here as
	// Compiled is. Nil is a publication nobody cut: every destination reads the whole
	// object. An empty, non-nil list is a deployment cut for no destination at all.
	Views []View

	// Builds is the commit each built resource runs at this revision, by resource id.
	Builds map[string]string
}

// View is one destination's object, as a publisher hands it over.
type View struct {
	Destination string
	Compiled    []byte
	// Hosts are the names the destination answers on, among the publication's.
	Hosts []string
}

// PublicationOf is a publication as manifests.proto carries it. It keeps the one
// distinction a repeated field cannot: nil views are a revision published whole, and
// an empty list one cut for no destination.
func PublicationOf(r *manifestsv1.PublishRequest) Publication {
	p := Publication{
		Project:     r.GetProject(),
		Environment: r.GetEnvironment(),
		Revision:    r.GetRevision(),
		Compiled:    r.GetCompiled(),
		Hosts:       r.GetHosts(),
		Builds:      r.GetBuilds(),
	}
	if r.GetCut() {
		p.Views = make([]View, 0, len(r.GetViews()))
		for _, v := range r.GetViews() {
			p.Views = append(p.Views, View{Destination: v.GetDestination(), Compiled: v.GetCompiled(), Hosts: v.GetHosts()})
		}
	}
	return p
}

// Proto is p as manifests.proto carries it.
func (p Publication) Proto() *manifestsv1.PublishRequest {
	r := &manifestsv1.PublishRequest{
		Project: p.Project, Environment: p.Environment, Revision: p.Revision,
		Compiled: p.Compiled, Hosts: p.Hosts, Cut: p.Views != nil, Builds: p.Builds,
		Views: make([]*manifestsv1.View, 0, len(p.Views)),
	}
	for _, v := range p.Views {
		r.Views = append(r.Views, &manifestsv1.View{Destination: v.Destination, Compiled: v.Compiled, Hosts: v.Hosts})
	}
	return r
}

// Manifest is one revision of one deployment: the whole object and every view.
type Manifest struct {
	Project, Environment string
	Revision             uint64
	// Object is the whole compiled object.
	Object ObjectID
	// Whole is a publication nobody cut: every destination reads Object.
	Whole bool
	// Views is each destination's object.
	Views map[string]ObjectID
	// Hosts is the names each destination answers on, sorted; a whole publication's
	// under "".
	Hosts map[string][]string
	// Builds is the commit each built resource runs, by resource id.
	Builds map[string]string
}

// Revision is one revision of a deployment kept: its manifest, and the manifest's
// own content address.
type Revision struct {
	Manifest Manifest
	ID       ObjectID
}

// ViewPointer is what one destination of one deployment runs now.
type ViewPointer struct {
	Object   ObjectID
	Revision uint64
	// Manifest is the revision's manifest, which names the whole object beside it.
	Manifest ObjectID
	// Hosts are the names the destination answers on at this revision.
	Hosts []string
	// Builds is the commit each built resource runs at this revision.
	Builds map[string]string
}

// Assignment is a deployment a destination holds a view of.
type Assignment struct {
	Project, Environment string
	View                 ViewPointer
}

// Source is where compiled projects come from: the two reads a manifests node offers,
// and no publish. Both a manifests node's state and a manifests client satisfy it.
type Source interface {
	Resolve(ctx context.Context, project, environment string) (Pointer, error)
	Object(ctx context.Context, id ObjectID) ([]byte, error)
}

// CanonicalHost is a name as every claim, lookup and cache keys it: trimmed,
// lowercased and without the root's trailing dot, so "Shop.Example.com." and
// "shop.example.com" are one name, as they are to DNS.
func CanonicalHost(fqdn string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(fqdn)), ".")
}
