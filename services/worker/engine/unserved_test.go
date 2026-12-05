package engine

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
)

// What is carried to a tier, what is refused by name, and for each refusal that a
// block of defaults alone is not one.

// untouched is the fixture as the author wrote it, servable or not.
func untouched(t *testing.T) *specs.Project {
	t.Helper()
	p, err := specs.Of(catalogue(t))
	require.NoError(t, err)
	return p
}

func appliedTo(t *testing.T, p *specs.Project, runtime, kind, name string) (invoke.Spec, error) {
	t.Helper()
	r, _, err := p.Resource(nil, kind, name)
	require.NoError(t, err)
	target := Target{Kind: kind, Name: name}
	workload := specs.ReadWorkloadBlock(r)
	pkg, err := packageOf(target, p, workload)
	require.NoError(t, err)
	spec := invoke.Spec{Runtime: runtime}
	return spec, appliedWith(&spec, target, p, r, pkg, workload)
}

func TestTheFixturesServicesAreRefusedByName(t *testing.T) {
	p := untouched(t)

	_, err := appliedTo(t, p, runtimeContainer, specs.KindService, "api")
	require.ErrorIs(t, err, ErrUnserved)
	require.ErrorContains(t, err, `liveness (GET /livez on port "http", replaced after 5 failures)`)

	_, err = appliedTo(t, p, runtimeContainer, specs.KindService, "db")
	require.ErrorIs(t, err, ErrUnserved)
	require.ErrorContains(t, err, "names the pull secret")

	_, err = appliedTo(t, p, runtimeContainer, specs.KindService, "worker-pool")
	require.ErrorIs(t, err, ErrUnserved)
	require.ErrorContains(t, err, "readiness asks the function")
}

func TestACPUCeilingAndAReadinessProbeAreCarried(t *testing.T) {
	spec, err := appliedTo(t, fixture(t), runtimeContainer, specs.KindService, "db")
	require.NoError(t, err, "the harness's copy is servable")
	require.Equal(t, int64(2000), spec.CPU)
	require.Equal(t, &invoke.Probe{Path: "/", Port: "pg"}, spec.Readiness)

	spec, err = appliedTo(t, fixture(t), runtimeContainer, specs.KindService, "api")
	require.NoError(t, err)
	require.Equal(t, &invoke.Probe{Path: "/healthz", Port: "http"}, spec.Readiness)
	require.Zero(t, spec.CPU, "api declares no ceiling, and none is invented")
}

// A SERVICE OFF THE CONTAINER TIER answers requests and listens on nothing, so its
// ports and probes are refused by name rather than dropped.
func TestAServiceOnTheWarpTierRefusesItsPortsAndProbes(t *testing.T) {
	_, err := appliedTo(t, fixture(t), specs.PackageTypeWarp, specs.KindService, "db")
	require.ErrorIs(t, err, ErrUnserved)
	require.ErrorContains(t, err, "ports pg are declared, and the warp tier answers requests and listens on no port")
	require.ErrorContains(t, err, "readiness or liveness is declared, and the warp tier probes nothing")
}

// judge applies a resource's own declarations in an empty project.
func judge(t *testing.T, runtime, kind string, r specs.Resource) (invoke.Spec, error) {
	t.Helper()
	return judgeRunning(t, runtime, kind, r, ranPackage{})
}

// judgeRunning is judge for a workload whose package says something of its own.
func judgeRunning(t *testing.T, runtime, kind string, r specs.Resource, pkg ranPackage) (invoke.Spec, error) {
	t.Helper()
	p, err := specs.Of(&pb.Compiled{Object: &pb.Root{Id: "Qmp"}})
	require.NoError(t, err)
	spec := invoke.Spec{Runtime: runtime}
	return spec, appliedWith(&spec, Target{Kind: kind, Name: "x"}, p, r, pkg, specs.ReadWorkloadBlock(r))
}

func TestACPUCeilingOnTheWasmTierIsRefused(t *testing.T) {
	_, err := judge(t, "wasm", specs.KindFunction, authored(t, specs.KindFunction, "package:\n    name: code\nexecution:\n    timeout: 5s\n    cpu: 250\n    memory: 8MB\n", wasmCode...))
	require.ErrorIs(t, err, ErrUnserved)
	require.ErrorContains(t, err, "execution.cpu is 250 millicores, and the wasm tier")

	_, err = judge(t, "wasm", specs.KindFunction, authored(t, specs.KindFunction, "package:\n    name: code\nexecution:\n    timeout: 5s\n    memory: 1MB\n", wasmCode...))
	require.NoError(t, err, "no ceiling, nothing to refuse")
}

// serviceYAML is a service with nothing beyond what one must declare.
const serviceYAML = "package:\n    name: code\nexecution:\n    memory: 8MB\nscale:\n    min: 1\n    max: 1\n"

// THE COMPILER WRITES A LIVENESS BLOCK NOBODY DID: its failures default to 3.
func TestADefaultedLivenessBlockIsNotRefused(t *testing.T) {
	plain := authored(t, specs.KindService, serviceYAML, warpCode...)
	liveness := specs.ReadService(plain).Liveness
	require.Equal(t, int64(3), *liveness.Failures)
	require.False(t, liveness.Declared)
	_, err := judge(t, runtimeContainer, specs.KindService, plain)
	require.NoError(t, err)

	_, err = judge(t, runtimeContainer, specs.KindService, authored(t, specs.KindService, serviceYAML+"liveness:\n    function:\n        name: check\n        namespace: /ops\n",
		append(warpCode, "/namespace/ops/meta.yaml", "name: ops\n",
			"/namespace/ops/package/check-code.yaml", "wasm: {}\n",
			"/namespace/ops/function/check.yaml", "package:\n    name: check-code\nexecution:\n    timeout: 5s\n    memory: 8MB\n")...))
	require.ErrorIs(t, err, ErrUnserved)
	require.ErrorContains(t, err, "liveness (the function check in /ops, replaced after 3 failures)")
}

func TestASandboxsOwnClockIsRefused(t *testing.T) {
	_, err := judge(t, runtimeContainer, specs.KindSandbox, authored(t, specs.KindSandbox, "package:\n    name: code\nexecution:\n    memory: 8MB\nlifetime:\n    idle: 10m\n", warpCode...))
	require.ErrorIs(t, err, ErrUnserved)
	require.ErrorContains(t, err, "lifetime (idle 10m0s, max none)")

	_, err = judge(t, runtimeContainer, specs.KindSandbox, specs.Resource{})
	require.NoError(t, err)
}

func TestAPullCredentialInANamespaceSaysWhere(t *testing.T) {
	pkg := ranPackage{Package: specs.Package{Name: "base", Source: specs.PackageSource{
		Kind: specs.PackageSourceKindImage, Image: "a/b:1", ImagePullSecretName: "Qmreg", ImagePullSecretNamespace: "/ops",
	}}}
	_, err := judgeRunning(t, runtimeContainer, specs.KindSandbox, specs.Resource{}, pkg)
	require.ErrorIs(t, err, ErrUnserved)
	require.ErrorContains(t, err, "its package base names the pull secret Qmreg in /ops")
}

func refusal(kind string, target specs.Resource) string {
	return unservable(specs.Reach{Kind: kind, Label: "it"}, target)
}

func TestACheckpointBudgetIsRefusedAndTheDefaultsAreNot(t *testing.T) {
	require.Empty(t, refusal(volumeKind, authored(t, volumeKind, "quota: 1GB\ncheckpoint:\n    interval: 1m\n    on_budget_exceeded: alert\n")))

	why := refusal(volumeKind, authored(t, volumeKind, "quota: 1GB\ncheckpoint:\n    interval: 1m\n    on_budget_exceeded: freeze-writes\n    rpo_budget: 5m\n"))
	require.Contains(t, why, "rpo_budget of 5m0s")
	require.Contains(t, why, "never freeze-writes")
}

func TestAnEncryptedCacheIsRefused(t *testing.T) {
	require.Empty(t, refusal(cacheKind, authored(t, cacheKind, "size: 1MB\nconsensus: crdt\n")))
	encrypted := authored(t, cacheKind, "size: 1MB\nconsensus: crdt\nencryption:\n    key:\n        name: key\n", "/secret/key.yaml", "rotation: 720h\n")
	key := specs.ReadCache(encrypted).Encryption.KeyName
	require.NotEmpty(t, key)
	require.Contains(t, refusal(cacheKind, encrypted), "encrypted with the secret "+key)
}

func TestWhatAWorkflowsDriversDoNotDoIsRefused(t *testing.T) {
	reach := specs.Reach{Kind: workflowKind, Label: "checkout"}
	workflow := func(top, call string) specs.Resource {
		return authored(t, workflowKind, "start: reserve\n"+top+"steps:\n    - name: reserve\n      call:\n          function: f\n"+call,
			append(wasmCode, "/function/f.yaml", "package:\n    name: code\nexecution:\n    timeout: 5s\n    memory: 8MB\n")...)
	}

	require.Empty(t, unservableWorkflow(reach, specs.ReadWorkflow(workflow("", ""))))
	require.Contains(t, unservableWorkflow(reach, specs.ReadWorkflow(workflow("concurrency: 50\n", ""))), "allows 50 runs in flight")
	require.Contains(t, unservableWorkflow(reach, specs.ReadWorkflow(workflow("", "          input: order.lines\n"))),
		`hands step "reserve" the input "order.lines"`)
	require.Contains(t, unservableWorkflow(reach, specs.ReadWorkflow(workflow("", "          result: reservation\n"))),
		`keeps step "reserve"'s answer as "reservation"`)

	// AND THROUGH THE ONE DOOR A GRANT IS DECIDED AT.
	require.Contains(t, refusal(workflowKind, workflow("concurrency: 2\n", "")), "runs in flight")
}

// wasmCode and warpCode are a package called code, for authored to put beside a
// workload.
var (
	wasmCode = []string{"/package/code.yaml", "wasm: {}\n"}
	warpCode = []string{"/package/code.yaml", "warp:\n    language: javascript\n    entry: worker.js\n"}
)

func fixture(t *testing.T) *specs.Project {
	t.Helper()
	p, err := specs.Load(compiled(t))
	require.NoError(t, err)
	return p
}
