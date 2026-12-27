package gen

import (
	v2 "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// core renders the part of a spec that is not a field list. Its mechanism never
// changes with the vocabulary, but the words it addresses by (the object key, the
// index segments, which kinds are scopes) are baked in at generation, so a node
// needs no DSL at runtime to learn them.
type core struct {
	Package string

	// GoImport is the compiled object's generated Go package.
	GoImport string

	// The three words an index key is written between.
	ProjectsSeg string
	BranchesSeg string
	LinksSeg    string
	// HostsSeg and GeneratedSeg are the index's families of names: a zone's, and
	// the cloud's.
	HostsSeg, GeneratedSeg string

	// NamespaceSeg is the one container that produces nothing, which is how a
	// lowered scope is told from an authored one.
	NamespaceSeg string

	// ScopeKinds is every kind that may be a scope, the namespace first.
	ScopeKinds []string

	// ZoneKind is the kind a cloud is authoritative for names under.
	ZoneKind string

	// CertificateKind is the kind whose names say which certificate serves a name.
	CertificateKind string

	// StatefulVerbs is, by kind, every verb that makes the workload asking it
	// stateful.
	StatefulVerbs map[string][]string
}

// RenderCore emits the reader core for a package.
func RenderCore(pkg string) ([]byte, error) {
	shape := v2.IndexShape()

	const namespace = "namespace"
	kinds := []string{namespace}
	for _, kind := range v2.ScopeKindNames() {
		if kind != namespace {
			kinds = append(kinds, kind)
		}
	}

	return exec("project.go.tmpl", core{
		Package:      pkg,
		GoImport:     v2Wire.GoImport,
		ProjectsSeg:  shape.Projects,
		BranchesSeg:  shape.Branches,
		LinksSeg:     shape.Links,
		HostsSeg:     shape.Hosts,
		GeneratedSeg: shape.Generated,
		NamespaceSeg: namespace,
		ScopeKinds:   kinds,
		ZoneKind:     "zone",

		CertificateKind: "certificate",
		StatefulVerbs:   v2.StatefulVerbs(),
	}, "specs core")
}
