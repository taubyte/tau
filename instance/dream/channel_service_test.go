//go:build dreaming && docker_integration

package dream_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/taubyte/tau/pkg/containers"

	storageService "github.com/taubyte/tau/services/storage"

	"github.com/stretchr/testify/require"

	nodeDream "github.com/taubyte/tau/instance/dream"
)

func TestAChannelServedByAContainerDeliversToItsNamedPort(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Services:  []string{service.Manifests, service.Worker, service.CM, storageService.Descriptor.Name, service.Registry, service.PLM, service.Builder, service.Auth},
		Container: containers.Docker,
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	pids := u.Pids()
	require.NotEmpty(t, pids)

	at := publish(t, u, pids[:1], deployed{name: "with/channel/service", host: "reserve.example.com"})[0]

	// THE GRANT CARRIES THE PORT'S NAME, and is not refused for naming one.
	spec, err := at.node.Worker().Resolve(t.Context(), at.function("dialer"))
	require.NoError(t, err)
	ports := map[string]string{}
	for _, grant := range spec.Reaches {
		require.Empty(t, grant.Refused)
		ports[grant.Label] = grant.Settings["serve/port"]
	}
	require.Equal(t, map[string]string{"reserve": "http", "echo": "tcp"}, ports)

	proof := fmt.Sprintf("/tau-channel-%d", time.Now().UnixNano())
	request := "GET " + proof + " HTTP/1.0\r\nHost: whoami\r\n\r\n"
	got := answered(t, at, "/dial/reserve", request)
	require.True(t, strings.HasPrefix(got, "HTTP/1.0 200"), got)
	require.Contains(t, got, "GET "+proof+" ")

	// THE END OF THE REQUEST REACHES THE CONTAINER: echo hangs up only once it has
	// read to the end of what it was sent, and the dialer and the container are on
	// one node.
	require.Equal(t, "hello "+proof+"\n", answered(t, at, "/dial/echo", proof+"\n"))
}

// answered is what the dialer answers once dialling path with body succeeds.
func answered(t *testing.T, at *running, path, body string) string {
	t.Helper()
	var last string
	var got []byte
	require.Eventually(t, func() bool {
		res, err := at.onCarrying(t.Context(), at.function("dialer"), http.MethodPost, path, body)
		if err != nil {
			last = err.Error()
			return false
		}
		last = fmt.Sprintf("%d %s", res.Status, res.Body)
		got = res.Body
		return res.Status == 200
	}, 3*time.Minute, time.Second, "the channel never reached the container's port: %s", &lastSaid{&last})
	return string(got)
}
