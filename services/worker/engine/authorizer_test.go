package engine

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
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
func guardedProject(t *testing.T, guard *pb.Authorizer) *specs.Project {
	t.Helper()

	link := func(path ...string) *pb.Strings {
		return &pb.Strings{Values: []string{"branches/main/projects/" + guardProject + "/" + strings.Join(path, "/")}}
	}
	proj, err := specs.Of(&pb.Compiled{
		Object: &pb.Root{
			Id:   guardProject,
			Name: "shop",
			Function: map[string]*pb.Function{
				guardFuncID: {
					Name: "keeper", Implements: "authorizer",
					Package:   &pb.PackageBlock{Name: guardPackageID},
					Execution: &pb.FunctionExecution{Call: "authorize", Memory: 8388608},
				},
				plainFuncID: {
					Name: "plain", Implements: "handler",
					Package:   &pb.PackageBlock{Name: guardPackageID},
					Execution: &pb.FunctionExecution{Call: "handle", Memory: 8388608},
				},
			},
			Package: map[string]*pb.Package{guardPackageID: {Name: "code", Type: "wasm"}},
			Cache: map[string]*pb.Cache{
				cacheOneID: {Name: "one", Size: 1000, Consensus: "crdt", Authorizer: guard},
			},
			Namespace: map[string]*pb.Namespace{
				nestedNSID: {
					Name: "local",
					Cache: map[string]*pb.Cache{
						// No namespace written, so the guard must be found in the parent.
						nestedCache: {Name: "deep", Size: 1000, Consensus: "crdt", Authorizer: &pb.Authorizer{Name: "keeper"}},
					},
				},
			},
		},
		Indexes: map[string]*pb.Strings{
			"projects/" + guardProject + "/function/keeper/links":                         link("function", guardFuncID),
			"projects/" + guardProject + "/function/plain/links":                          link("function", plainFuncID),
			"projects/" + guardProject + "/cache/one/links":                               link("cache", cacheOneID),
			"projects/" + guardProject + "/namespace/local/links":                         link("namespace", nestedNSID),
			"projects/" + guardProject + "/namespace/" + nestedNSID + "/cache/deep/links": link("namespace", nestedNSID, "cache", nestedCache),
		},
	})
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
	proj := guardedProject(t, &pb.Authorizer{Name: "keeper"})

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Empty(t, grant.Refused)
	require.Equal(t, "keeper", grant.Settings["authorizer/name"])
	require.Equal(t, "/", grant.Settings["authorizer/namespace"],
		"the project root, stated rather than left empty for a reader to guess")
}

func TestAnOmittedGuardNamespaceWalksOutFromTheTarget(t *testing.T) {
	proj := guardedProject(t, &pb.Authorizer{Name: "keeper"})

	grant := guardOf(t, proj, []string{"local"}, "deep", nestedCache)
	require.Empty(t, grant.Refused, "the guard is in the parent and the walk goes outward")
	require.Equal(t, "keeper", grant.Settings["authorizer/name"])
	require.Equal(t, "/local", grant.Settings["authorizer/namespace"],
		"where the walk STARTED, which is what the tier needs to resolve it again")
}

func TestAGuardThatImplementsTheHandlerIsRefused(t *testing.T) {
	proj := guardedProject(t, &pb.Authorizer{Name: "plain"})

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Contains(t, grant.Refused, "plain")
	require.Contains(t, grant.Refused, "rather than an authorizer")
	require.False(t, grant.Allows("get"), "a refused grant allows nothing")
	require.Empty(t, grant.Settings["authorizer/name"], "and carries no guard to be asked")
}

func TestAGuardThatResolvesToNothingIsRefused(t *testing.T) {
	proj := guardedProject(t, &pb.Authorizer{Name: "ghost"})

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
	proj := guardedProject(t, &pb.Authorizer{Name: "ghost"})
	target, _, err := proj.Resource(nil, "cache", "one")
	require.NoError(t, err)

	grant := invoke.Grant{Kind: "cache", Label: "one", Ops: []string{"get"}, Refused: "already unservable"}
	guardedBy(proj, Target{Project: "shop", Environment: "prod"}, target, cacheOneID, &grant)
	require.Equal(t, "already unservable", grant.Refused)
}
