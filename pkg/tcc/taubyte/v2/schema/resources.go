package schema

import (
	"strings"

	"github.com/taubyte/tau/pkg/tcc/interp"
)

// Instance is one compiled resource or scope and where it lives. Telling a resource
// from an access block, list or namespace is the engine's walk, so consumers use it.
type Instance = interp.Instance

// Resources is every resource in a compiled project, in a stable order.
func Resources(obj map[string]any) []Instance {
	var out []Instance
	for _, in := range interp.Instances(kindRootNode(), obj) {
		if in.Resource {
			out = append(out, in)
		}
	}
	return out
}

// Scopes is every scope in a compiled project (an authored namespace, or a
// lowered resource in its container role), in a stable order; Scope is the one
// holding it. It supplies the `{kind}` of LayoutOf().Scope, since a scope path is
// names only.
func Scopes(obj map[string]any) []Instance {
	var out []Instance
	for _, in := range interp.Instances(kindRootNode(), obj) {
		if in.Container {
			out = append(out, in)
		}
	}
	return out
}

// ScopeKinds is what KIND of scope each scope path is, which is what fills in
// LayoutOf().Scope's `{kind}` for every level of a path.
func ScopeKinds(obj map[string]any) map[string]string {
	out := map[string]string{}
	for _, s := range Scopes(obj) {
		out[strings.TrimPrefix(s.Scope+"/"+s.Name, "/")] = s.Kind
	}
	return out
}
