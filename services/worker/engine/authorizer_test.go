package engine

import (
	"strings"
	"testing"
	"time"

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
	rootedCache    = "4b1e7f0a-5c2d-4e8f-9a3b-6d7c8e9f0a1b"
)

// guardedProject is one cache guarded by `authorizer`, plus two caches one
// namespace down guarded by the SAME name: one writing no namespace, which is
// its own and holds no guard, and one writing the root.
func guardedProject(t *testing.T, guard string) *specs.Project {
	t.Helper()

	link := func(path ...string) *pb.Strings {
		return &pb.Strings{Values: []string{"branches/main/projects/" + guardProject + "/" + strings.Join(path, "/")}}
	}
	proj, err := specs.Of(&pb.Compiled{
		Object: &pb.Root{
			Id:           guardProject,
			Name:         "shop",
			Environments: map[string]*pb.RootEnvironmentsEntry{"prod": {Branches: []string{"main"}}},
			Function: map[string]*pb.Function{
				guardFuncID: {
					Name: "keeper", Implements: "authorizer",
					Package:   guardPackageID,
					Execution: &pb.FunctionExecution{Call: "authorize", Memory: 8388608, Timeout: int64(time.Second)},
				},
				plainFuncID: {
					Name: "plain", Implements: "handler",
					Package:   guardPackageID,
					Execution: &pb.FunctionExecution{Call: "handle", Memory: 8388608, Timeout: int64(time.Second)},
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
						nestedCache: {Name: "deep", Size: 1000, Consensus: "crdt", Authorizer: "keeper"},
						rootedCache: {Name: "rooted", Size: 1000, Consensus: "crdt", Authorizer: "/keeper"},
					},
				},
			},
		},
		Indexes: map[string]*pb.Strings{
			"projects/" + guardProject + "/function/keeper/links":                           link("function", guardFuncID),
			"projects/" + guardProject + "/function/plain/links":                            link("function", plainFuncID),
			"projects/" + guardProject + "/cache/one/links":                                 link("cache", cacheOneID),
			"projects/" + guardProject + "/namespace/local/links":                           link("namespace", nestedNSID),
			"projects/" + guardProject + "/namespace/" + nestedNSID + "/cache/deep/links":   link("namespace", nestedNSID, "cache", nestedCache),
			"projects/" + guardProject + "/namespace/" + nestedNSID + "/cache/rooted/links": link("namespace", nestedNSID, "cache", rootedCache),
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
	proj := guardedProject(t, "keeper")

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Empty(t, grant.Refused)
	require.Equal(t, "/keeper", grant.Settings[settingAuthorizer], "the path from the root, stated rather than left for a reader to resolve")
}

func TestAGuardIsLookedForWhereItsPathSays(t *testing.T) {
	proj := guardedProject(t, "keeper")

	grant := guardOf(t, proj, []string{"local"}, "deep", nestedCache)
	require.Contains(t, grant.Refused, "not in this project", "a bare name is in the target's own scope, which holds no guard")

	grant = guardOf(t, proj, []string{"local"}, "rooted", rootedCache)
	require.Empty(t, grant.Refused)
	require.Equal(t, "/keeper", grant.Settings[settingAuthorizer])
}

func TestAGuardThatImplementsTheHandlerIsRefused(t *testing.T) {
	proj := guardedProject(t, "plain")

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Contains(t, grant.Refused, "plain")
	require.Contains(t, grant.Refused, "rather than an authorizer")
	require.False(t, grant.Allows("get"), "a refused grant allows nothing")
	require.Empty(t, grant.Settings[settingAuthorizer], "and carries no guard to be asked")
}

func TestAGuardThatResolvesToNothingIsRefused(t *testing.T) {
	proj := guardedProject(t, "ghost")

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Contains(t, grant.Refused, "ghost")
	require.False(t, grant.Allows("get"))
}

func TestAnUnguardedTargetCarriesNoGuard(t *testing.T) {
	proj := guardedProject(t, "")

	grant := guardOf(t, proj, nil, "one", cacheOneID)
	require.Empty(t, grant.Refused)
	require.NotContains(t, grant.Settings, settingAuthorizer)
}

func TestAGuardDoesNotOverwriteAnExistingRefusal(t *testing.T) {
	proj := guardedProject(t, "ghost")
	target, _, err := proj.Resource(nil, "cache", "one")
	require.NoError(t, err)

	grant := invoke.Grant{Kind: "cache", Label: "one", Ops: []string{"get"}, Refused: "already unservable"}
	guardedBy(proj, Target{Project: "shop", Environment: "prod"}, target, cacheOneID, &grant)
	require.Equal(t, "already unservable", grant.Refused)
}
