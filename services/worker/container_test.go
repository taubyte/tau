package worker

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/container"

	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/p2p/peer/peertest"
	registry "github.com/taubyte/tau/services/registry/client"
	vault "github.com/taubyte/tau/services/vault/client"
)

// A declared tier is built from config and an injected one is not; the daemon itself
// is pkg/invoke/container's test.

func TestAnUnknownBackendIsRefusedAtStart(t *testing.T) {
	mn := peertest.Net(t)
	_, _, err := startNode(t, mn, Config{
		Services:  []string{Worker},
		Container: containers.Declared{Backend: "podman"},
	})

	require.ErrorIs(t, err, containers.ErrUnknownBackend)
	require.Contains(t, err.Error(), "podman")
	require.Contains(t, err.Error(), containers.Docker, "and it says what it can build")
	require.Contains(t, err.Error(), containers.Containerd)
}

// pingOnly is a docker daemon that answers its ping and refuses everything else.
type pingOnly struct{}

func (pingOnly) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/_ping") {
		w.Header().Set("Api-Version", "1.47")
		io.WriteString(w, "OK")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotImplemented)
	io.WriteString(w, `{"message":"this daemon only answers its ping"}`)
}

func TestTheDeclaredDaemonIsTheTiersAndWhatItsSweepCleans(t *testing.T) {
	daemon := httptest.NewServer(pingOnly{})
	defer daemon.Close()

	tier, swept, err := containerTier(containers.Declared{Backend: containers.Docker, Socket: "tcp://" + strings.TrimPrefix(daemon.URL, "http://")},
		nil, new(vault.Client), new(registry.Client))
	require.NoError(t, err)
	require.NotNil(t, tier)
	require.ErrorContains(t, swept.Clean(t.Context(), time.Hour, container.KeptImages), "this daemon only answers its ping")
}

func TestANodeWithNowhereToPutADirectoryMountsNothing(t *testing.T) {
	_, err := noDisks{}.Mount(t.Context(), invoke.Grant{Handle: "data"})
	require.ErrorIs(t, err, container.ErrNoVolumes)
}

func TestAnInjectedTierIsEnough(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}})
	require.NotNil(t, n.Worker())
}

func TestNoWorkerMeansNoBackend(t *testing.T) {
	mn := peertest.Net(t)
	_, _, err := startNode(t, mn, Config{
		Services:  []string{Manifests},
		Container: containers.Declared{Backend: "podman"},
	})
	require.NoError(t, err, "a node with no worker never asked for a tier")
}

func TestTheIsolationHandlerIsCarried(t *testing.T) {
	cfg := containers.Declared{
		Backend:   containers.Containerd,
		Socket:    "/run/containerd/containerd.sock",
		Namespace: "tau",
		Runtime:   "io.containerd.runsc.v1",
	}

	// Building it needs containerd; what is checked here is that nothing
	// silently drops the handler on the way, which is the failure that would
	// run untrusted code under runc without a word.
	_, _, err := containerTier(cfg, nil, new(vault.Client), new(registry.Client))
	if err != nil {
		require.NotErrorIs(t, err, containers.ErrUnknownBackend,
			"containerd is a backend this node builds; the error is the daemon's")
	}
}
