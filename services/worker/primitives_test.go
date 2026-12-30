package worker

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifests "github.com/taubyte/tau/services/manifests/client"
	primitivesService "github.com/taubyte/tau/services/primitives/client"
	"github.com/taubyte/tau/services/worker/client"
)

// A send and an append reach the primitives service and land in its namespace. That
// a guest's call arrives here at all is a dream test's.

const (
	primJobsID  = "8746407d-ca47-8679-b1b1-2b8ac435f075"
	primAuditID = "60354a1e-0093-8d8d-89af-7fff31ea3a67"
)

// withPrimitives is a project declaring one of each type; the service reads their
// settings from it.
func withPrimitives(t testing.TB) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml":    projectYAML,
		"/sync/jobs.yaml":  "id: " + primJobsID + "\nqueue:\n    consensus: raft\n    visibility_timeout: 1m\n",
		"/sync/audit.yaml": "id: " + primAuditID + "\nlog:\n    consensus: raft\n",
	})
}

// handleOf is what a grant carries: the deployment and the resource id, and
// nothing else.
func handleOf(id string) invoke.Grant {
	return invoke.Grant{Kind: "sync", Label: id, Handle: "shop/prod/" + id}
}

// holdingSync is a node that reaches the service, with the project published and the
// group formed — the two things every send below rests on. The group forms off the
// request path, so the cloud's primitives node is started once it has a leader.
func holdingSync(t *testing.T, mn *taupeer.Mocknet, cfg Config) *node {
	t.Helper()

	n, _, _ := makeNode(t, mn, cfg)
	n.Manifests().Publish(t, manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: withPrimitives(t),
	})
	return n
}

// send is a send through the node, sent again while the network failed it: an item is
// stored once under its id.
func send(t *testing.T, n *node, grant invoke.Grant, id string, data []byte) error {
	t.Helper()
	return rpctest.Sent(t, func() error { return n.syncs.Send(t.Context(), grant, id, data) })
}

func TestASendThroughTheNodeLandsInThePrimitivesNamespace(t *testing.T) {
	mn := peertest.Net(t)
	n := holdingSync(t, mn, Config{Services: []string{Manifests, Worker, Primitives}})
	jobs := handleOf(primJobsID)

	require.NoError(t, send(t, n, jobs, "order-1", []byte("ship it")))

	primitives := n.Primitives(t)
	depth, err := rpctest.Again(t, func() (primitivesService.Depth, error) { return primitives.Depth(t.Context(), jobs) })
	require.NoError(t, err)
	require.Equal(t, uint64(1), depth.Ready, "the service does not hold the item")
}

func TestQueueDepthAnswersFromTheService(t *testing.T) {
	mn := peertest.Net(t)
	n := holdingSync(t, mn, Config{Services: []string{Manifests, Worker, Primitives}})
	jobs := handleOf(primJobsID)

	require.NoError(t, send(t, n, jobs, "order-1", []byte("ship it")))

	ready, claimed := depthOf(t, n, jobs.Handle)
	require.Equal(t, 1, ready)
	require.Zero(t, claimed)
}

func TestASendToAQueueNobodyDeclaredIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	n := holdingSync(t, mn, Config{Services: []string{Manifests, Worker, Primitives}})

	// A REFUSAL CROSSES THE WIRE AS ITS ARM, the one a caller acts on, wherever the
	// service runs: two refusals share its status, so neither name survives it.
	err := send(t, n, handleOf("QmNothingDeclaresThis"), "1", []byte("x"))
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.ErrorContains(t, err, primitivesService.ErrNotDeclared.Error())
}

func TestALogAppendedThroughTheNodeIsReadBackFromTheService(t *testing.T) {
	mn := peertest.Net(t)
	n := holdingSync(t, mn, Config{Services: []string{Manifests, Worker, Primitives}})
	audit := handleOf(primAuditID)

	cursor, err := n.syncs.Append(t.Context(), audit, "first", []byte("first"))
	require.NoError(t, err)
	require.NotEmpty(t, cursor)

	_, err = n.syncs.Append(t.Context(), audit, "second", []byte("second"))
	require.NoError(t, err)

	primitives := n.Primitives(t)
	read, err := rpctest.Again(t, func() ([]wasmtier.Record, error) { return primitives.Read(t.Context(), audit, "", 10) })
	require.NoError(t, err)
	require.Len(t, read, 2)
	require.Equal(t, "first", string(read[0].Data))
	require.Equal(t, "second", string(read[1].Data))
}

// cronProject is a project of one function and one cron firing it, compiled by tcc as
// a build compiles one.
func cronProject(t *testing.T) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml":           projectYAML,
		"/package/code.yaml":      "id: 7a1b7561-cb3d-8210-accc-7163dcf4c182\nwasm: {}\n",
		"/function/checkout.yaml": "id: 6dfadd7a-8f79-882d-b5d2-099f33c4c7d8\npackage: code\nexecution:\n    call: handle\n    timeout: 5s\n    memory: 16MB\n",
		"/cron/nightly.yaml":      "id: 77e85e92-9e5f-8558-b825-473440db8f14\nschedule: \"0 3 * * *\"\nfunction:\n    checkout:\n        ops: [invoke]\n",
	})
}

// A worker lists every cron in the deployments placed in its region over its protocol,
// for a primitives node to fire: one in a deployment nothing has asked for included.
func TestAWorkerListsItsRegionsCronsOverItsProtocol(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}})
	c, err := client.New(n.host.Peer())
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })

	crons, err := rpctest.Again(t, func() ([]client.Schedule, error) { return c.Crons(t.Context()) })
	require.NoError(t, err)
	require.Empty(t, crons, "nothing deployed, nothing scheduled")

	compiled := cronProject(t)
	n.Manifests().Publish(t, manifests.Publication{
		Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled,
		Views: []manifests.View{{Destination: schema.DefaultRegion, Compiled: compiled}},
	})

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		crons, err = c.Crons(t.Context())
		assert.NoError(ct, err)
		assert.NotEmpty(ct, crons, "the cron of a deployment no request has touched")
	}, 30*time.Second, 20*time.Millisecond)
	require.Len(t, crons, 1)
	require.Equal(t, "nightly", crons[0].Name)
	require.Equal(t, []client.Callee{{
		Address: client.Target{Project: projectID, Environment: "prod", Kind: "function", Name: "checkout"},
		Handle:  specs.Handle(projectID, "prod", "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"),
	}}, crons[0].Fires, "each fire with the handle placement knows its target by")
}
