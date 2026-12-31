//go:build dreaming && docker_integration

package dream_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/taubyte/tau/pkg/containers"

	storageService "github.com/taubyte/tau/services/storage"

	"github.com/stretchr/testify/require"

	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/specs"
)

func TestAServiceAnswersThroughTheGateway(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Services:  []string{service.Manifests, service.Worker, service.CM, service.Gateway, service.Placement, storageService.Descriptor.Name, service.Registry, service.PLM, service.Builder, service.Auth},
		Container: containers.Docker,
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	pids := u.Pids()
	require.NotEmpty(t, pids)

	// NOTHING IS STAGED: the image is the artifact, named in the document.
	at := publish(t, u, pids[:1], deployed{name: "with/service", host: "whoami.example.com"})[0]

	whoami := specs.Address{Project: at.project, Environment: "prod", Kind: "service", Name: "whoami"}

	// A path only the container could answer with: whoami echoes the request line
	// into its body.
	proof := fmt.Sprintf("/tau-proof-%d", time.Now().UnixNano())
	servedThroughTheGateway(t, at, whoami, proof, func(body string) bool { return strings.Contains(body, "GET "+proof+" ") })
}

// AN IMAGE THE CLOUD BUILT FROM A DOCKERFILE answers as one somebody else built does:
// the build keeps it in the registry, and the worker loads it from there into its
// daemon. The page, and the file holding the build's argument, are only in that
// image, and only in the stage the package names: the last one never serves.
func TestAServiceBuiltFromADockerfileAnswersThroughTheGateway(t *testing.T) {
	at := deployServing(t, "with/package/dockerfile", "site.example.com",
		service.Manifests, service.Worker, service.Gateway, storageService.Descriptor.Name, service.Registry)

	site := specs.Address{Project: at.project, Environment: "prod", Kind: "service", Name: "site"}
	for path, want := range map[string]string{
		"/":             "built from a Dockerfile\n",
		"/greeting.txt": "hello from a Dockerfile\n",
	} {
		servedThroughTheGateway(t, at, site, path, func(body string) bool { return body == want })
	}
}

// servedThroughTheGateway asks the gateway in front of at for path until it answers
// 200 with a body ok accepts, and says what it last got when it never does.
func servedThroughTheGateway(t *testing.T, at *running, svc specs.Address, path string, ok func(body string) bool) {
	t.Helper()

	// A REAL SOCKET IN FRONT OF THE GATEWAY, so the request is HTTP on the wire and
	// not a handler call.
	edge := httptest.NewServer(at.node.Handler())
	t.Cleanup(edge.Close)

	var last string
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, edge.URL+path, nil)
		if err != nil {
			last = err.Error()
			return false
		}
		req.Host = at.host
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			last = err.Error()
			return false
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		last = fmt.Sprintf("%d: %s", res.StatusCode, body)
		if res.StatusCode != http.StatusOK {
			// The gateway gives a status, not a cause; the worker says why, so a red run names
			// it.
			_, werr := at.on(t.Context(), svc, http.MethodGet, path)
			last += fmt.Sprintf(" (the worker says: %v)", werr)
		}
		return res.StatusCode == http.StatusOK && ok(string(body))
	}, 3*time.Minute, time.Second,
		// A cold pull or load and first start fit this budget.
		"%s never answered %s: %s", svc.Name, path, &lastSaid{&last})
}
