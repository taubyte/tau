package worker

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/register"
	"github.com/taubyte/tau/pkg/specs"

	workerv2 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v2"
)

func target(kind, name string, scope ...string) *workerv2.Target {
	return &workerv2.Target{
		Project: "shop", Environment: "prod", Scope: scope, Kind: kind, Name: name,
	}
}

func invokeOver(t *testing.T, h *harness, tgt *workerv2.Target) *workerv2.InvokeResponse {
	t.Helper()
	res, err := h.Client.Invoke(t.Context(), connect.NewRequest(&workerv2.InvokeRequest{
		Target: tgt, Method: "GET", Path: "/orders",
	}))
	require.NoError(t, err)
	return res.Msg
}

func TestTheWholeChain(t *testing.T) {
	h := newHarness(t)

	res := invokeOver(t, h, target("service", "api"))
	require.Equal(t, int32(200), res.GetStatus())
	require.Equal(t, []string{"/orders"}, res.GetHeaders()["X-Path"].GetValues())

	started := h.Runtime.specs()
	require.Len(t, started, 1)
	spec := started[0]

	require.Equal(t, "oci", spec.Runtime, "read off the package's type, not a table here")
	require.Equal(t, "ghcr.io/acme/api:1.4", spec.Artifact)
	require.Equal(t, int64(512_000_000), spec.Memory, "512MB, in bytes, from execution/memory")
	require.Equal(t, 80, spec.Concurrency)
	require.Contains(t, spec.Name, "shop/prod/service/")

	// And the instance answered with the spec it was started from, which is
	// how this test knows the request reached the code and not just the pool.
	var served invoke.Spec
	require.NoError(t, json.Unmarshal(res.GetBody(), &served))
	require.Equal(t, spec.Artifact, served.Artifact)
}

func TestTheTierComesFromTheVocabulary(t *testing.T) {
	h := newHarness(t)

	invokeOver(t, h, target("function", "checkout"))

	spec := h.Runtime.specs()[0]
	require.Equal(t, "wasm", spec.Runtime)
	// The seam was asked as a `package` about the package; artifact_test.go asserts the
	// arguments.
	require.Equal(t, "registry/shop/prod/package@sha256:QmS4ustL54uo8FzR9455qaxZwuMiUhyvMcX9Ba8nUH4uVv",
		spec.Artifact)
	require.Equal(t, int64(32_000_000), spec.Memory)
	require.Equal(t, 20*time.Second, spec.Timeout, "a duration compiles to nanoseconds and comes back a duration")
}

func TestANameResolvesInTheScopeThatAsked(t *testing.T) {
	h := newHarness(t)

	invokeOver(t, h, target("function", "relay", "shop", "local"))
	invokeOver(t, h, target("service", "api", "shop", "local"))

	started := h.Runtime.specs()
	require.Len(t, started, 2)
	require.NotEqual(t, started[0].Name, started[1].Name)

	// The same api reached from the root and from a grandchild scope is one
	// instance, because it is one resource.
	invokeOver(t, h, target("service", "api"))
	require.Len(t, h.Runtime.specs(), 2, "no third cold start: the third call found the api's instance warm")
}

func TestABuiltResourceIsRefusedRatherThanGuessedAt(t *testing.T) {
	h := newBareHarness(t)

	_, err := h.Client.Invoke(t.Context(), connect.NewRequest(&workerv2.InvokeRequest{
		Target: target("service", "worker_pool"),
	}))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.Contains(t, connect.CodeOf(err).String()+err.Error(), "worker_pool")

	// With a resolver, the same target runs.
	with := newHarness(t)
	invokeOver(t, with, target("service", "worker_pool"))
	require.Contains(t, with.Runtime.specs()[0].Artifact, "registry/shop/prod/package@sha256:")
}

// A SECRET IS NEVER HANDED OVER, so a workload whose environment once carried one now
// starts with its literals alone, whatever vault the node has.
func TestASecretIsNeverInAWorkloadsEnvironment(t *testing.T) {
	h := newHarness(t, WithSecrets(&forgetting{}))
	invokeOver(t, h, target("service", "api"))

	env := h.Runtime.specs()[0].Env
	require.Equal(t, map[string]string{"LOG_LEVEL": "info", "REGION": "region-1"}, env)
}

func TestTheCompiledProjectIsFetchedOnce(t *testing.T) {
	h := newHarness(t)

	for range 5 {
		invokeOver(t, h, target("service", "api"))
	}

	resolves, objects := h.Register.counts()
	require.Equal(t, 1, objects, "the object crossed the wire once")
	require.Equal(t, 5, resolves, "and the pointer is the registry's to keep, asked every time")
}

// A deploy takes effect on the next request: the pointer is asked of the registry
// every time, and the registry is what keeps it until the register says it moved.
func TestADeployTakesEffectOnTheNextRequest(t *testing.T) {
	vault := &forgetting{}
	h := newHarness(t, WithSecrets(vault))

	invokeOver(t, h, target("service", "api"))
	require.Equal(t, int64(512_000_000), h.Runtime.specs()[0].Memory)
	require.Empty(t, vault.deployments(), "a deployment's first object ended no resource")

	// A second deploy: the same project with one number changed.
	next := withAPIMemory(t, compiled(t), 1_024_000_000)
	_, err := h.Register.Register.Publish(t.Context(), register.Publication{
		Project: "shop", Environment: "prod", Revision: 2, Compiled: next,
	})
	require.NoError(t, err)

	invokeOver(t, h, target("service", "api"))
	started := h.Runtime.specs()
	require.Len(t, started, 2, "a new revision never shares an instance with the old")
	require.Equal(t, int64(1_024_000_000), started[1].Memory)
	require.NotEqual(t, started[0].Revision, started[1].Revision)
	// The resources of the object the deploy replaced have ended, and so has what
	// they read from the vault.
	require.Equal(t, []register.Deployment{{Project: "shop", Environment: "prod"}}, vault.deployments())
	invokeOver(t, h, target("service", "api"))
	require.Len(t, vault.deployments(), 1, "the same object ended its resources twice")
}

func TestOnlyOneFetchPerObjectUnderLoad(t *testing.T) {
	h := newHarness(t)

	done := make(chan error, 16)
	for range 16 {
		go func() {
			_, err := h.Worker.Resolve(t.Context(), Target{
				Project: "shop", Environment: "prod", Kind: "function", Name: "checkout",
			})
			done <- err
		}()
	}
	for range 16 {
		require.NoError(t, <-done)
	}

	_, objects := h.Register.counts()
	require.Equal(t, 1, objects)
}

func TestTheProjectCacheIsBounded(t *testing.T) {
	h := newHarnessWith(t, Config{MaxProjects: 2, PointerTTL: time.Nanosecond})

	for revision := range uint64(5) {
		next := withAPIMemory(t, compiled(t), 100_000_000+int64(revision))
		_, err := h.Register.Register.Publish(t.Context(), register.Publication{
			Project: "shop", Environment: "prod", Revision: revision + 2, Compiled: next,
		})
		require.NoError(t, err)

		h.clock.advance(time.Second)
		invokeOver(t, h, target("service", "api"))
	}

	require.LessOrEqual(t, h.Worker.Loaded(), 2)
}

func TestAFailedLoadIsNotRemembered(t *testing.T) {
	h := newHarness(t)
	h.Register.breakObjects(true)

	_, err := h.Worker.Resolve(t.Context(), Target{
		Project: "shop", Environment: "prod", Kind: "service", Name: "api",
	})
	require.Error(t, err)
	require.Zero(t, h.Worker.Loaded())

	h.Register.breakObjects(false)

	_, err = h.Worker.Resolve(t.Context(), Target{
		Project: "shop", Environment: "prod", Kind: "service", Name: "api",
	})
	require.NoError(t, err)
}

func TestWhatIsMissingSaysWhichKindOfMissing(t *testing.T) {
	h := newHarness(t)

	type testCase struct {
		name string
		req  *workerv2.InvokeRequest
		want connect.Code
	}
	for _, c := range []testCase{
		{"no target at all", &workerv2.InvokeRequest{}, connect.CodeInvalidArgument},
		{"an empty target", &workerv2.InvokeRequest{Target: &workerv2.Target{}}, connect.CodeInvalidArgument},
		{"no such resource", &workerv2.InvokeRequest{Target: target("service", "nope")}, connect.CodeNotFound},
		{"no such environment", &workerv2.InvokeRequest{Target: &workerv2.Target{
			Project: "shop", Environment: "staging", Kind: "service", Name: "api",
		}}, connect.CodeNotFound},
		{"a kind nothing runs", &workerv2.InvokeRequest{Target: target("cache", "orders")}, connect.CodeFailedPrecondition},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := h.Client.Invoke(t.Context(), connect.NewRequest(c.req))
			require.Error(t, err)
			require.Equal(t, c.want, connect.CodeOf(err))
		})
	}
}

func TestTheCodeTable(t *testing.T) {
	type testCase struct {
		err  error
		want connect.Code
	}
	for _, c := range []testCase{
		{ErrNoTarget, connect.CodeInvalidArgument},
		{register.ErrNotPublished, connect.CodeNotFound},
		{register.ErrNoObject, connect.CodeNotFound},
		{specs.ErrNotFound, connect.CodeNotFound},
		{ErrNoRuntime, connect.CodeFailedPrecondition},
		{ErrAmbiguous, connect.CodeFailedPrecondition},
		{ErrNoArtifact, connect.CodeFailedPrecondition},
		{ErrNoSecrets, connect.CodeFailedPrecondition},
		{invoke.ErrNoRuntime, connect.CodeFailedPrecondition},
		{invoke.ErrAtCapacity, connect.CodeResourceExhausted},
		{context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{register.ErrMalformedPointer, connect.CodeDataLoss},
		{specs.ErrBadIndex, connect.CodeDataLoss},
		{specs.ErrNoObject, connect.CodeDataLoss},
		{specs.ErrNoID, connect.CodeDataLoss},
		{context.Canceled, connect.CodeUnavailable},
	} {
		require.Equal(t, c.want, connect.CodeOf(wire(c.err)), "%v", c.err)
	}
}

// withAPIMemory is one deploy's worth of change: the same project with a
// different number on one resource, which is what makes it a different object.
func withAPIMemory(t *testing.T, base []byte, memory int64) []byte {
	t.Helper()

	var doc map[string]any
	require.NoError(t, json.Unmarshal(base, &doc))

	object := doc["object"].(map[string]any)
	for _, r := range object["service"].(map[string]any) {
		res := r.(map[string]any)
		if res["name"] == "api" {
			res["execution"].(map[string]any)["memory"] = memory
		}
	}

	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return out
}

var errRefused = errors.New("the secrets service refused")

type artifactFunc func(ctx context.Context, project, environment, kind, resourceID string) (string, error)

func (f artifactFunc) Artifact(ctx context.Context, project, environment, kind, resourceID string) (string, error) {
	return f(ctx, project, environment, kind, resourceID)
}

// forgetting is a vault recording the deployments whose secrets it was told to
// forget.
type forgetting struct {
	mu     sync.Mutex
	forgot []register.Deployment
}

func (f *forgetting) ForgetDeployment(project, environment string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forgot = append(f.forgot, register.Deployment{Project: project, Environment: environment})
}

func (f *forgetting) deployments() []register.Deployment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.forgot)
}

func TestTheClientIsTheSameWorker(t *testing.T) {
	h := newHarness(t)
	c := newWorkerClient(t, h)

	res, err := c.Invoke(t.Context(), specs.Address{
		Project: "shop", Environment: "prod", Kind: "service", Name: "api",
	}, &invoke.Request{Method: "GET", Path: "/orders"})
	require.NoError(t, err)
	require.Equal(t, 200, res.Status)
	require.Equal(t, []string{"/orders"}, res.Headers["X-Path"])

	// A nil request is one with nothing in it rather than a panic: a queue
	// delivery and a channel dial both carry no method and no path.
	_, err = c.Invoke(t.Context(), specs.Address{
		Project: "shop", Environment: "prod", Kind: "service", Name: "api",
	}, nil)
	require.NoError(t, err)
}

func TestAFunctionOnATierThisNodeLacksIsRefusedByName(t *testing.T) {
	h := build(t, Config{}, resolvers()...)
	h.Register.Register = publishedDocs(t, map[string]string{
		"/package/module.yaml": "id: QmQhhiXXgeW3Z5Q5JjH9VF5cQkn4ZCPU4nAKUgc2z2GwMe\ntype: warp\n",
		"/function/greet.yaml": "id: QmQhhiXXgeW3Z5Q5JjH9VF5cQkn4ZCPU4nAKUgc2z2GwMd\npackage:\n    name: module\nexecution:\n    timeout: 5s\n    memory: 16MB\n",
	})
	greet := specs.Address{Project: "shop", Environment: "prod", Kind: "function", Name: "greet"}

	spec, err := h.Worker.Resolve(t.Context(), greet)
	require.NoError(t, err)
	require.Equal(t, specs.PackageTypeWarp, spec.Runtime)
	_, called := spec.Settings[specs.WorkloadBlockKeyExecutionCall]
	require.False(t, called, "a module's default export is its tier's to know")

	_, err = newWorkerClient(t, h).Invoke(t.Context(), greet, &invoke.Request{Method: "GET", Path: "/"})
	require.ErrorIs(t, err, invoke.ErrNoRuntime)
	require.ErrorContains(t, err, `"warp"`)
	require.Empty(t, h.Runtime.specs(), "nothing was started on another tier")
}

func TestEverySentinelSurvivesTheWireToTheClient(t *testing.T) {
	h := newBareHarness(t)
	c := newWorkerClient(t, h)

	at := func(kind, name string) specs.Address {
		return specs.Address{Project: "shop", Environment: "prod", Kind: kind, Name: name}
	}

	_, err := c.Invoke(t.Context(), specs.Address{}, nil)
	require.ErrorIs(t, err, ErrNoTarget)

	_, err = c.Invoke(t.Context(), at("service", "nope"), nil)
	require.ErrorIs(t, err, specs.ErrNotFound)

	_, err = c.Invoke(t.Context(), specs.Address{
		Project: "shop", Environment: "staging", Kind: "service", Name: "api",
	}, nil)
	require.ErrorIs(t, err, register.ErrNotPublished)

	_, err = c.Invoke(t.Context(), at("cache", "orders"), nil)
	require.ErrorIs(t, err, ErrNoRuntime)

	_, err = c.Invoke(t.Context(), at("service", "worker_pool"), nil)
	require.ErrorIs(t, err, ErrNoArtifact)

	// A status this package did not build passes through rather than being
	// forced into a sentinel it does not mean.
	plain := errors.New("no route to peer")
	require.Equal(t, plain, unwire(plain))
	require.Equal(t, connect.CodeUnavailable,
		connect.CodeOf(unwire(connect.NewError(connect.CodeUnavailable, errors.New("something else")))))
}

func TestAWebsiteIsServedAtItsGatewayAndNeverRun(t *testing.T) {
	h := newHarness(t)

	// What a website is is the gateway it compiled into, which reads its package's
	// files; nothing runs one, so asking the worker to is refused by name.
	_, err := newWorkerClient(t, h).Invoke(t.Context(),
		specs.Address{Project: "shop", Environment: "prod", Kind: "website", Name: "storefront"},
		&invoke.Request{Method: "GET", Path: "/"})
	require.ErrorIs(t, err, ErrNoRuntime)
	require.Empty(t, h.Runtime.specs(), "nothing was started")

	// A resource with no settings carries none, rather than an empty map every
	// tier has to check for.
	invokeOver(t, h, target("service", "api"))
	require.Nil(t, h.Runtime.specs()[0].Settings)
}

func TestTheEntrypointAndTheWorldReachTheTier(t *testing.T) {
	h := newHarness(t)

	invokeOver(t, h, target("function", "checkout"))
	spec := h.Runtime.specs()[0]

	require.Equal(t, "checkout", spec.Settings["execution/call"])
	require.Equal(t, "handler", spec.Settings["implements"],
		"the schema defaults it, so a resource that says nothing still says handler")
}

func TestTheEgressAllowlistReachesTheTier(t *testing.T) {
	h := newHarness(t)

	invokeOver(t, h, target("function", "charge_card"))
	require.Equal(t, []string{"api.stripe.com"}, h.Runtime.specs()[0].Egress)

	// A resource that declared none carries none, which the tier reads as
	// nowhere rather than as anywhere.
	h2 := newHarness(t)
	invokeOver(t, h2, target("function", "reserve_stock"))
	require.Empty(t, h2.Runtime.specs()[0].Egress)
}

// meter records what the service accounted for.
type meter struct {
	mu     sync.Mutex
	events []Accounted
}

func (m *meter) Record(_ context.Context, ev Accounted) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev)
}

func (m *meter) seen() []Accounted {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Accounted(nil), m.events...)
}

func TestAnInvocationIsAccounted(t *testing.T) {
	m := &meter{}
	h := newHarness(t, WithMeter(m))

	invokeOver(t, h, target("service", "api"))

	events := m.seen()
	require.Len(t, events, 1)
	ev := events[0]

	require.Equal(t, OpInvoke, ev.Op)
	require.Equal(t, "shop", ev.Project)
	require.Equal(t, "prod", ev.Environment)
	require.Equal(t, "service", ev.Kind)
	require.Equal(t, "api", ev.Name)

	// What it was allowed, not what it used.
	require.Equal(t, int64(512_000_000), ev.Memory)

	require.NotEmpty(t, ev.Revision)
}

func TestARefusedInvocationIsAccounted(t *testing.T) {
	m := &meter{}
	h := newHarness(t, WithMeter(m))

	_, err := h.Worker.Invoke(t.Context(), Target{
		Project: "shop", Environment: "prod", Kind: "function", Name: "not-a-function",
	}, &invoke.Request{})
	require.Error(t, err)

	events := m.seen()
	require.Len(t, events, 1)
	require.Equal(t, OpRefuse, events[0].Op)
	require.Equal(t, "not-a-function", events[0].Name)
	require.Empty(t, events[0].Revision, "nothing resolved, so nothing to reconcile against")
}

func TestNoMeterIsTheOrdinaryCase(t *testing.T) {
	h := newHarness(t)
	res := invokeOver(t, h, target("service", "api"))
	require.Equal(t, int32(200), res.GetStatus())
}

func TestWithMeterRefusesNil(t *testing.T) {
	require.Error(t, WithMeter(nil)(&options{}))
}
