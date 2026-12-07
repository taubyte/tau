package specs_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// typed_test reads the vocabulary's own compiled fixture through the generated
// types, one test per thing a flat reader could not say: an entry, a value that
// may be absent, a block the compiler wrote on the author's behalf, a type's own
// branch, and the constants a consumer compares against.

func resource(t *testing.T, scope []string, kind, name string) specs.Resource {
	t.Helper()
	r, _, err := load(t).Resource(scope, kind, name)
	require.NoError(t, err)
	return r
}

func TestEntriesAreReadPerEntry(t *testing.T) {
	api := specs.ReadService(resource(t, nil, specs.KindService, "api"))
	require.Equal(t, int64(8080), api.Ports["http"].Number)
	require.Equal(t, int64(9090), api.Ports["metrics"].Number)

	require.Equal(t, "info", api.Variables["LOG_LEVEL"].Value)
	require.Equal(t, specs.VariablesEntryAsEnv, api.Variables["LOG_LEVEL"].As)

	shop := specs.ReadGateway(resource(t, nil, specs.KindGateway, "shop"))
	require.Equal(t, specs.GatewayRoutingRoutes, shop.Routing)
	require.Len(t, shop.Routes, 1)
	route := shop.Routes[0]
	require.Equal(t, "/checkout", route.Path)
	require.Equal(t, specs.GatewayRoutesEntryMatchPrefix, route.Match)
	require.Equal(t, []string{"POST"}, route.Methods)
	require.Equal(t, specs.GatewayRoutesEntryHandlerKindService, route.Handler.Kind)
	require.Equal(t, "api", route.Handler.Name)
	require.Equal(t, "http", route.Handler.Port)
	require.Equal(t, "redact", shop.Transformer, "one transformer, on the gateway")

	wf := specs.ReadWorkflow(resource(t, nil, specs.KindWorkflow, "checkout"))
	require.Equal(t, "reserve", wf.Start)
	require.Len(t, wf.Steps, 3)
	reserve := wf.Steps[0]
	require.Equal(t, "reserve", reserve.Name)
	require.Equal(t, "reserve-stock", reserve.Call.Function)
	require.Equal(t, "order.lines", reserve.Call.Input)
	require.Equal(t, "reservation", reserve.Call.Result)
	require.Equal(t, int64(4), *reserve.Attempts)
	require.Equal(t, "5s", reserve.Backoff.Interval)
	require.Equal(t, 2.0, *reserve.Backoff.Factor)
	require.Equal(t, "1m", reserve.Backoff.Ceiling)
	require.True(t, reserve.Backoff.Declared)

	settle := wf.Steps[1]
	require.Equal(t, "30s", settle.Wait)
	require.False(t, settle.Call.Declared, "a wait calls nothing")
	require.False(t, settle.Backoff.Declared)
	require.Nil(t, settle.Backoff.Factor)

	// WHAT A LOWERING WRITES IS DECLARED, so it reads like anything else.
	start := wf.Entry["start"]
	require.Equal(t, specs.KindSync, start.Kind)
	require.Equal(t, "checkout-reserve", start.Name)
	require.Equal(t, "send", start.As)

	p, err := specs.Of(&pb.Compiled{Object: &pb.Root{Id: "p1", Environments: map[string]*pb.RootEnvironmentsEntry{
		"prod": {Branches: []string{"main"}, Shadows: map[string]*pb.RootEnvironmentsEntryShadowsEntry{
			"preview": {Branches: []string{"feat"}},
		}},
	}}})
	require.NoError(t, err)
	envs := p.Environments()
	require.Equal(t, []schema.Environment{{Name: "prod", Branches: []string{"main"},
		Shadows: []schema.Environment{{Name: "preview", Branches: []string{"feat"}, Of: "prod"}}}}, envs)
}

func TestAbsentIsNotZero(t *testing.T) {
	db := specs.ReadService(resource(t, nil, specs.KindService, "db"))
	require.Equal(t, int64(2000), *db.Execution.Cpu)
	api := specs.ReadService(resource(t, nil, specs.KindService, "api"))
	require.Nil(t, api.Execution.Cpu, "no cpu was written")
	require.Equal(t, int64(512_000_000), api.Execution.Memory)

	receipts := specs.ReadStorage(resource(t, nil, specs.KindStorage, "receipts"))
	require.NotNil(t, receipts.Instances.Limit, "a limit of 0 is written, and is an answer")
	require.Equal(t, int64(0), *receipts.Instances.Limit)
	chat := specs.ReadBus(resource(t, nil, specs.KindBus, "presence"))
	require.Nil(t, chat.Instances.Limit)
	require.False(t, chat.Instances.Declared)

	orders := specs.ReadCache(resource(t, nil, specs.KindCache, "orders"))
	require.True(t, *orders.Replicated)
	require.Equal(t, 24*time.Hour, *orders.Ttl)
	sessions := specs.ReadCache(resource(t, []string{"shop"}, specs.KindCache, "sessions"))
	require.Nil(t, sessions.Replicated, "unset, which is neither true nor false")

	opus := specs.ReadModel(resource(t, nil, specs.KindModel, "opus"))
	require.Equal(t, int64(4096), *opus.Parameters.MaxTokens)
	require.Equal(t, 0.2, *opus.Parameters.Temperature)
	require.Nil(t, opus.Parameters.TopP)
	require.Equal(t, specs.ModelInferenceKindRemote, opus.Inference.Kind)
	require.Equal(t, "https://api.anthropic.com", opus.Inference.RemoteEndpoint)
}

func TestADefaultedBlockIsNotADeclaredOne(t *testing.T) {
	pool := specs.ReadService(resource(t, nil, specs.KindService, "worker-pool"))
	require.NotNil(t, pool.Liveness.Failures, "the default is in the object")
	require.Equal(t, int64(3), *pool.Liveness.Failures)
	require.False(t, pool.Liveness.Declared, "and is not evidence anybody wrote a probe")
	require.True(t, pool.Readiness.Declared)
	require.Equal(t, specs.ServiceReadinessKindFunction, pool.Readiness.Kind)

	api := specs.ReadService(resource(t, nil, specs.KindService, "api"))
	require.True(t, api.Liveness.Declared)
	require.Equal(t, specs.ServiceLivenessKindHttp, api.Liveness.Kind)
	require.Equal(t, "/livez", api.Liveness.HttpPath)

	site := specs.ReadGateway(resource(t, nil, specs.KindGateway, "api"))
	require.Equal(t, specs.GatewayRoutingRouter, site.Routing)
	require.Empty(t, site.Routes, "a router gateway carries no routes")
	require.Equal(t, "edge-router", site.Router)

	vol := specs.ReadVolume(resource(t, nil, specs.KindVolume, "pgdata"))
	require.Equal(t, 15*time.Minute, *vol.Checkpoint.Interval)
	require.Equal(t, int64(20_000_000_000), vol.Quota)
}

func TestATypedKindReadsItsOwnBranch(t *testing.T) {
	orders := specs.ReadDatabase(resource(t, nil, specs.KindDatabase, "orders"))
	require.Equal(t, specs.DatabaseTypeSql, orders.Type)
	require.True(t, orders.Sql.Declared)
	require.False(t, orders.Kv.Declared)
	require.Equal(t, "postgres", orders.Sql.Engine)
	require.Equal(t, "db.example.com:5432", orders.Sql.Host)
	require.Equal(t, specs.DatabaseSqlTlsVerifyFull, orders.Sql.Tls)
	require.NotEmpty(t, orders.Sql.Credentials)

	knowledge := specs.ReadDatabase(resource(t, nil, specs.KindDatabase, "knowledge"))
	require.Equal(t, specs.DatabaseTypeVector, knowledge.Type)
	require.Equal(t, int64(1536), *knowledge.Vector.Dimensions)
	require.Equal(t, "cosine", knowledge.Vector.Metric)

	queue := specs.ReadSync(resource(t, nil, specs.KindSync, "orders"))
	require.Equal(t, specs.SyncTypeQueue, queue.Type)
	require.Equal(t, specs.SyncQueueConsensusRaft, queue.Queue.Consensus)
	require.Equal(t, int64(3), *queue.Queue.MaxAttempts)
	require.Equal(t, 45*time.Second, *queue.Queue.VisibilityTimeout)
	require.NotEmpty(t, queue.Queue.DeadLetter)
	require.Nil(t, queue.Queue.RetryFactor)
	require.False(t, queue.Log.Declared)

	audit := specs.ReadSync(resource(t, nil, specs.KindSync, "audit"))
	require.Equal(t, specs.SyncTypeLog, audit.Type)
	require.Equal(t, 30*24*time.Hour, *audit.Log.RetentionAge)
	require.Nil(t, audit.Log.RetentionSize)

	receipts := specs.ReadStorage(resource(t, nil, specs.KindStorage, "receipts"))
	require.Equal(t, specs.StorageTypeObject, receipts.Type)
	require.True(t, *receipts.Object.Versioning)
	require.Equal(t, int64(1_000_000_000), receipts.Size)
}

func TestSharedBlocksReadTheSameFromAnyKind(t *testing.T) {
	cache := specs.ReadCache(resource(t, nil, specs.KindCache, "orders"))
	db := specs.ReadDatabase(resource(t, nil, specs.KindDatabase, "profiles"))
	for _, a := range []string{cache.Authorizer, db.Authorizer} {
		require.Equal(t, "/shop/tier-check", a)
	}
	require.Equal(t, "/shop/tier-check", specs.ReadAuthorizerBlock(resource(t, nil, specs.KindCache, "orders")).Authorizer, "read off any kind")
	require.Empty(t, specs.ReadAuthorizerBlock(resource(t, nil, specs.KindPackage, "reserve-stock-code")).Authorizer, "a kind with no guard names none")
	r := resource(t, nil, specs.KindDatabase, "tokens")
	require.Equal(t, specs.ReadInstances(r), specs.ReadDatabase(r).Instances)
	require.Equal(t, specs.InstancesAdmissionValidator, specs.ReadInstances(r).Admission)

	pkg := specs.ReadPackage(resource(t, nil, specs.KindPackage, "reserve-stock-code"))
	require.Equal(t, "services/reserve", pkg.Source.Value, "the short form, at the block's own key")
	require.Equal(t, specs.PackageBuildKindSteps, pkg.Build.Kind)
}

func TestTheKeysAreTheCompiledPaths(t *testing.T) {
	require.Equal(t, int64(3), *specs.ReadSync(resource(t, nil, specs.KindSync, "orders")).Queue.MaxAttempts)
	require.Equal(t, "postgres", specs.ReadDatabase(resource(t, nil, specs.KindDatabase, "orders")).Sql.Engine)
	require.Equal(t, "number", specs.ServicePortsEntryKeyNumber, "an entry's keys are its own")
}
