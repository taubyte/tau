//go:build dreaming

package dream_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	storageService "github.com/taubyte/tau/services/storage"

	"github.com/stretchr/testify/require"

	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/containers"
)

// A CODE PUSH CHANGES WHAT RUNS AND NOTHING ELSE. The build publishes a new artifact
// for the same resource; the configuration, and so the compiled object, is untouched.
// The function served before the push has a warm instance, and the next request must
// still be answered by the code just built.
func TestACodePushIsWhatTheNextRequestRuns(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Services: []string{
			service.Manifests, service.Worker, service.Gateway, service.Database, service.Primitives,
			storageService.Descriptor.Name, service.Registry, service.PLM, service.Builder, service.Auth, service.CM,
			service.Placement,
		},
		Container: containers.Docker,
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	pids := u.Pids()[:1]

	at := deployed{name: "with/function/wasm", host: "hello.example.com"}
	r := publish(t, u, pids, at)[0]

	before := r.ask(t, http.MethodGet, "/")
	require.Equal(t, 200, before.Code, "the first build answered")
	require.Equal(t, "/", before.Header().Get("x-path"), "and it is the handler")

	// The push changes one line of the handler: the header it answers the path in.
	tree := assembled(t, at.name)
	source := filepath.Join(tree, "services", "hello", "src", "lib.rs")
	code, err := os.ReadFile(source)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(code), `"x-path"`))
	require.NoError(t, os.WriteFile(source, []byte(strings.Replace(string(code), `"x-path"`, `"x-pushed"`, 1)), 0o644))
	build(t, u, at.name, tree)

	var after *httptest.ResponseRecorder
	require.Eventually(t, func() bool {
		after = r.ask(t, http.MethodGet, "/")
		return after.Header().Get("x-pushed") != ""
	}, time.Minute, 50*time.Millisecond, "the second build never answered")
	require.Equal(t, 200, after.Code)
	require.Equal(t, "/", after.Header().Get("x-pushed"), "the code just built answers")
	require.Empty(t, after.Header().Get("x-path"), "the instance warmed by the first build is not what answers after the push")
}
