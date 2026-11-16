package engine

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
)

// Guard resolution against hand-built projects. The compiler already refuses a
// guard that is not an authorizer (checks.go), so the fixture cannot carry these
// cases; this tests the second line of defence, a compiled object not from tcc.

const (
	guardProject   = "09b83a85-a957-8020-b4be-3f4bc085572b"
	cacheOneID     = "9f827f0d-88c3-8d74-bab8-d288ffcaae3f"
	guardFuncID    = "f5392c74-4b28-811d-90de-5e89ad14938c"
	plainFuncID    = "43ec2809-a183-864c-b1a6-ebf4329c11cb"
	guardPackageID = "639edb4e-04fb-8a5f-818c-8fd5023ad38d"
	nestedCache    = "c159a6dd-0fd4-8dc3-9d03-2ea410e10bc1"
	nestedNSID     = "d26a90a5-2bbc-8dfa-93c6-01c6c0d38bbb"
)

// guardedProject is one cache guarded by `authorizer`, plus a second cache one
// namespace down guarded by the SAME name with no namespace written — which is
// what proves the walk goes outward from the target.
func guardedProject(t *testing.T, guard map[string]any) *specs.Project {
	t.Helper()

	doc := map[string]any{
		"object": map[string]any{
			"id":   guardProject,
			"name": "shop",
			"function": map[string]any{
				guardFuncID: map[string]any{
					"name": "keeper", "implements": "authorizer",
					"package":   map[string]any{"name": guardPackageID},
					"execution": map[string]any{"call": "authorize", "memory": 8388608},
				},
				plainFuncID: map[string]any{
					"name": "plain", "implements": "handler",
					"package":   map[string]any{"name": guardPackageID},
					"execution": map[string]any{"call": "handle", "memory": 8388608},
				},
			},
			"package": map[string]any{
				guardPackageID: map[string]any{"name": "code", "type": "wasm"},
			},
			"cache": map[string]any{
				cacheOneID: map[string]any{
					"name": "one", "size": 1000, "consensus": "crdt", "authorizer": guard,
				},
			},
			"namespace": map[string]any{
				nestedNSID: map[string]any{
					"name": "local",
					"cache": map[string]any{
						nestedCache: map[string]any{
							// No namespace written, so the guard must be found in the parent.
							"name": "deep", "size": 1000, "consensus": "crdt",
							"authorizer": map[string]any{"name": "keeper"},
						},
					},
				},
			},
		},
		"indexes": map[string]any{
			"projects/" + guardProject + "/function/keeper/links": []any{
				"branches/main/projects/" + guardProject + "/function/" + guardFuncID},
			"projects/" + guardProject + "/function/plain/links": []any{
				"branches/main/projects/" + guardProject + "/function/" + plainFuncID},
			"projects/" + guardProject + "/cache/one/links": []any{
				"branches/main/projects/" + guardProject + "/cache/" + cacheOneID},
			"projects/" + guardProject + "/namespace/local/links": []any{
				"branches/main/projects/" + guardProject + "/namespace/" + nestedNSID},
			"projects/" + guardProject + "/namespace/" + nestedNSID + "/cache/deep/links": []any{
				"branches/main/projects/" + guardProject + "/namespace/" + nestedNSID + "/cache/" + nestedCache},
		},
	}

	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	proj, err := specs.Load(raw)
	require.NoError(t, err)
	return proj
}

func guardOf(t *testing.T, proj *specs.Project, scope []string, name, id string) invoke.Grant {
	t.Helper()

	target, _, err := proj.Resource(scope, "cache", name)
	require.NoError(t, err)

	grant := invoke.Grant{Kind: "cache", Label: name, Ops: []string{"get"}}
	guardedBy(proj, Target{Project: "shop", Environment: "prod"}, target, id, &grant)
	return grant
}

func TestAGuardResolvesToAnAuthorizer(t *testing.T) {
	proj := guardedProject(t, map[string]any{"name": "keeper"})

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Empty(t, grant.Refused)
	require.Equal(t, "keeper", grant.Settings["authorizer/name"])
	require.Equal(t, "/", grant.Settings["authorizer/namespace"],
		"the project root, stated rather than left empty for a reader to guess")
}

func TestAnOmittedGuardNamespaceWalksOutFromTheTarget(t *testing.T) {
	proj := guardedProject(t, map[string]any{"name": "keeper"})

	grant := guardOf(t, proj, []string{"local"}, "deep", nestedCache)
	require.Empty(t, grant.Refused, "the guard is in the parent and the walk goes outward")
	require.Equal(t, "keeper", grant.Settings["authorizer/name"])
	require.Equal(t, "/local", grant.Settings["authorizer/namespace"],
		"where the walk STARTED, which is what the tier needs to resolve it again")
}

func TestAGuardThatImplementsTheHandlerIsRefused(t *testing.T) {
	proj := guardedProject(t, map[string]any{"name": "plain"})

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Contains(t, grant.Refused, "plain")
	require.Contains(t, grant.Refused, "rather than an authorizer")
	require.False(t, grant.Allows("get"), "a refused grant allows nothing")
	require.Empty(t, grant.Settings["authorizer/name"], "and carries no guard to be asked")
}

func TestAGuardThatResolvesToNothingIsRefused(t *testing.T) {
	proj := guardedProject(t, map[string]any{"name": "ghost"})

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Contains(t, grant.Refused, "ghost")
	require.False(t, grant.Allows("get"))
}

func TestAnUnguardedTargetCarriesNoGuard(t *testing.T) {
	proj := guardedProject(t, nil)

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Empty(t, grant.Refused)
	require.NotContains(t, grant.Settings, "authorizer/name")
}

func TestAGuardDoesNotOverwriteAnExistingRefusal(t *testing.T) {
	proj := guardedProject(t, map[string]any{"name": "ghost"})
	target, _, err := proj.Resource(nil, "cache", "one")
	require.NoError(t, err)

	grant := invoke.Grant{Kind: "cache", Label: "one", Ops: []string{"get"}, Refused: "already unservable"}
	guardedBy(proj, Target{Project: "shop", Environment: "prod"}, target, cacheOneID, &grant)
	require.Equal(t, "already unservable", grant.Refused)
}
