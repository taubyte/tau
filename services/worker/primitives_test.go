package worker

import (
	"encoding/json"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/manifests"
	primitivesService "github.com/taubyte/tau/services/primitives"
	"github.com/taubyte/tau/services/worker/engine"
)

// A send and an append reach the primitives service and land in its namespace. That
// a guest's call arrives here at all is a dream test's.

const (
	primJobsID  = "8746407d-ca47-8679-b1b1-2b8ac435f075"
	primAuditID = "60354a1e-0093-8d8d-89af-7fff31ea3a67"
)

// withPrimitives is a project declaring one of each type; the service reads their
// settings from it.
func withPrimitives() []byte {
	return []byte(`{
		"object": {
			"id": "` + projectID + `",
			"name": "shop",
			"sync": {
				"` + primJobsID + `": {
					"name": "jobs", "type": "queue",
					"queue": {"consensus": "raft", "visibility_timeout": 60000000000}
				},
				"` + primAuditID + `": {
					"name": "audit", "type": "log",
					"log": {"consensus": "raft"}
				}
			}
		},
		"indexes": {
			"projects/` + projectID + `/sync/jobs/links": [
				"branches/main/projects/` + projectID + `/sync/` + primJobsID + `"],
			"projects/` + projectID + `/sync/audit/links": [
				"branches/main/projects/` + projectID + `/sync/` + primAuditID + `"]
		}
	}`)
}

// handleOf is what a grant carries: the deployment and the resource id, and
// nothing else.
func handleOf(id string) invoke.Grant {
	return invoke.Grant{Kind: "sync", Label: id, Handle: "shop/prod/" + id}
}

// holdingSync is a node that runs the service, with the project published and the
// group formed — the two things every send below rests on.
func holdingSync(t *testing.T, mn *taupeer.Mocknet, cfg Config) *node {
	t.Helper()

	n, _, _ := makeNode(t, mn, cfg)

	_, err := n.Manifests().Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: withPrimitives(),
	})
	require.NoError(t, err)

	// THE GROUP FORMS OFF THE REQUEST PATH, so a test that called straight into
	// it would be testing ErrForming. The mock is instant; waiting for it is
	// what makes the assertions below deterministic rather than fast.
	require.NoError(t, n.Primitives().WaitForLeader(t.Context()))
	return n
}

func TestASendThroughTheNodeLandsInThePrimitivesNamespace(t *testing.T) {
	mn := peertest.Net(t)
	n := holdingSync(t, mn, Config{Services: []string{Manifests, Worker, Primitives}})
	jobs := handleOf(primJobsID)

	require.NoError(t, n.syncs.Send(t.Context(), jobs, "order-1", []byte("ship it")))

	depth, err := n.Primitives().Local().Depth(t.Context(), jobs)
	require.NoError(t, err)
	require.Equal(t, uint64(1), depth.Ready, "the service does not hold the item")
}

func TestQueueDepthAnswersFromTheService(t *testing.T) {
	mn := peertest.Net(t)
	n := holdingSync(t, mn, Config{Services: []string{Manifests, Worker, Primitives}})
	jobs := handleOf(primJobsID)

	require.NoError(t, n.syncs.Send(t.Context(), jobs, "order-1", []byte("ship it")))

	ready, claimed, ok := n.QueueDepth(jobs.Handle)
	require.True(t, ok)
	require.Equal(t, 1, ready)
	require.Zero(t, claimed)
}

func TestASendToAQueueNobodyDeclaredIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	n := holdingSync(t, mn, Config{Services: []string{Manifests, Worker, Primitives}})

	// A REFUSAL CROSSES THE WIRE AS ITS ARM, the one a caller acts on, wherever the
	// service runs: two refusals share its status, so neither name survives it.
	err := n.syncs.Send(t.Context(), handleOf("QmNothingDeclaresThis"), "1", []byte("x"))
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.ErrorContains(t, err, primitivesService.ErrNotDeclared.Error())
}

func TestALogAppendedThroughTheNodeIsReadBackFromTheService(t *testing.T) {
	mn := peertest.Net(t)
	n := holdingSync(t, mn, Config{Services: []string{Manifests, Worker, Primitives}})
	audit := handleOf(primAuditID)

	cursor, err := n.syncs.Append(t.Context(), audit, []byte("first"))
	require.NoError(t, err)
	require.NotEmpty(t, cursor)

	_, err = n.syncs.Append(t.Context(), audit, []byte("second"))
	require.NoError(t, err)

	read, err := n.Primitives().Local().Read(t.Context(), audit, "", 10)
	require.NoError(t, err)
	require.Len(t, read, 2)
	require.Equal(t, "first", string(read[0].Data))
	require.Equal(t, "second", string(read[1].Data))
}

// cronProject is a project of one function and one cron firing it, compiled by tcc as
// a build compiles one.
func cronProject(t *testing.T) []byte {
	t.Helper()
	fs := afero.NewMemMapFs()
	for path, doc := range map[string]string{
		"/project.yaml":           "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n",
		"/package/code.yaml":      "id: 7a1b7561-cb3d-8210-accc-7163dcf4c182\ntype: wasm\n",
		"/function/checkout.yaml": "id: 6dfadd7a-8f79-882d-b5d2-099f33c4c7d8\npackage:\n    name: code\nexecution:\n    call: handle\n    timeout: 5s\n    memory: 16MB\n",
		"/cron/nightly.yaml":      "id: 77e85e92-9e5f-8558-b825-473440db8f14\nschedule: \"0 3 * * *\"\nfunction:\n    checkout:\n        ops: [invoke]\n",
	} {
		require.NoError(t, afero.WriteFile(fs, path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch("main"), schema.WithProject(projectID))
	require.NoError(t, err)
	obj, _, err := c.Compile(t.Context())
	require.NoError(t, err)
	raw, err := json.Marshal(obj.Flat())
	require.NoError(t, err)
	return raw
}

// A worker lists every cron in the deployments placed in its region over its protocol,
// for a primitives node to fire: one in a deployment nothing has asked for included.
func TestAWorkerListsItsRegionsCronsOverItsProtocol(t *testing.T) {
	mn := peertest.Net(t)
	n, h, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}})
	c, err := engine.NewClient(h, h.ID())
	require.NoError(t, err)
	t.Cleanup(c.Close)

	crons, err := c.Crons(t.Context())
	require.NoError(t, err)
	require.Empty(t, crons, "nothing deployed, nothing scheduled")

	compiled := cronProject(t)
	_, err = n.Manifests().Local().Publish(t.Context(), manifests.Publication{
		Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled,
		Views: []manifests.View{{Destination: schema.DefaultRegion, Compiled: compiled}},
	})
	require.NoError(t, err)

	crons, err = c.Crons(t.Context())
	require.NoError(t, err)
	require.Len(t, crons, 1, "the cron of a deployment no request has touched")
	require.Equal(t, "nightly", crons[0].Name)
	require.Equal(t, []engine.Target{{Project: projectID, Environment: "prod", Kind: "function", Name: "checkout"}}, crons[0].Fires)
}
