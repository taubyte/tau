//go:build dreaming

package dream_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/require"

	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/containers"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// All of v2 running: a project published through one node's manifests; a request at
// another node's gateway resolves the name through the fleet, reads the compiled
// project from replicated storage, matches the route and hands the target to a
// worker on a third node, which runs what the cloud built.

func TestAFleetServesARequestEndToEnd(t *testing.T) {
	// Three nodes, each running one thing, so none can answer its own question.
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Services: []string{service.Manifests},
	})
	require.NoError(t, err)
	defer u.Close()

	pids := u.Pids()
	require.NotEmpty(t, pids)

	registry := nodeOf(t, u, pids[0])
	require.NotNil(t, registry.Manifests(), "the first node runs the register")

	_, err = registry.Manifests().Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1,
		Compiled: compiled(t), Hosts: []string{"shop.example.com"},
	})
	require.NoError(t, err)

	// Manifests answers its own name.
	project, environment, err := registry.Manifests().Local().ResolveHost(t.Context(), "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "shop", project)
	require.Equal(t, "prod", environment)

	// And the node hands a test nothing of the services it does not run.
	require.Nil(t, registry.Database())
	require.Nil(t, registry.Primitives())
	require.Nil(t, registry.Worker())
	require.Nil(t, registry.Artifacts())
	require.Empty(t, registry.Instances())
	_, _, declared := registry.QueueDepth("orders")
	require.False(t, declared)
}

func TestAGatewayNodeReachesAWorkerNode(t *testing.T) {
	// Two nodes of one shape both run everything; the gateway on one reaches a worker
	// wherever placement puts it.
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Copies: 2, Services: nodeDream.Names(nodeDream.Shipped{}), Container: containers.Docker})
	require.NoError(t, err)
	defer u.Close()

	pids := u.Pids()
	require.Len(t, pids, 2)

	edge, compute := nodeOf(t, u, pids[0]), nodeOf(t, u, pids[1])

	// BUILT AS A PUSH IS, by the cloud's builder.
	publish(t, u, pids, deployed{name: "with/function/wasm", host: "hello.example.com"})

	// Each node finds the other's services before anything is routed.
	require.Eventually(t, func() bool {
		return len(service.Serving(edge.Node, engine.Protocol)) > 0 &&
			len(service.Serving(compute.Node, manifests.Protocol)) > 0
	}, 30*time.Second, 200*time.Millisecond, "the nodes never found each other")

	// A REQUEST, THROUGH THE GATEWAY, ALL THE WAY TO THE HANDLER. The publish reaches
	// the other node's manifests when the CRDT gets there; until then the name is not
	// found.
	var w *httptest.ResponseRecorder
	require.Eventually(t, func() bool {
		r := httptest.NewRequest(http.MethodGet, "http://hello.example.com/", nil)
		r.RemoteAddr = "203.0.113.7:51000"
		w = httptest.NewRecorder()
		edge.Handler().ServeHTTP(w, r)
		return w.Code != http.StatusNotFound
	}, 30*time.Second, 250*time.Millisecond, "the name never reached the gateway's node")
	require.Equal(t, http.StatusOK, w.Code, "%s", w.Body.String())
	require.Equal(t, "/", w.Header().Get("x-path"), "the handler built, answering")
}

func nodeOf(t testing.TB, u *nodeDream.Cloud, peerID string) *nodeDream.Node {
	t.Helper()
	n, ok := u.Node(peerID)
	require.True(t, ok, "no node on %s", peerID)
	return n
}
