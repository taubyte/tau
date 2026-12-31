//go:build dreaming

package dream_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement/client"
	storageService "github.com/taubyte/tau/services/storage"
)

// A channel is the one path where a workload reaches another workload: a guest's
// `dial` lands inside a second guest. Both ends are one component deployed under
// two names, so an echoed body prefixed by the protocol came back through the far
// end. projects/with/channel is compiled.

func TestAGuestDialsAChannelAndASecondGuestAnswers(t *testing.T) {
	r := deploy(t, "with/channel/function", "reserve.example.com")

	// The grant carries the resolved server, asked of the compiled project (idOf).
	spec, err := r.node.Worker().Resolve(t.Context(), r.function("dialer"))
	require.NoError(t, err)
	require.Len(t, spec.Reaches, 1)
	require.Empty(t, spec.Reaches[0].Refused, "a function answers it and no port is named")
	require.Equal(t, r.project+"/prod/"+r.idOf(t, "channel", "reserve"), spec.Reaches[0].Handle)

	// `serve/name` is the server's path from the root (ByName), so the far end is
	// located in the running deployment.
	require.Equal(t, "/server", spec.Reaches[0].Settings["serve/name"])

	// The dial lands inside the other guest: only it could prefix the protocol name.
	// A dial nothing answers yet is sent again, as the channel's contract says a
	// caller does: nothing is placed until a worker has reported itself.
	var res *invoke.Response
	for deadline := time.Now().Add(placedBudget); ; time.Sleep(50 * time.Millisecond) {
		res, err = r.onCarrying(t.Context(), r.function("dialer"), http.MethodPost, "/dial/reserve", "hello")
		if err != nil || !strings.HasPrefix(string(res.Body), "no-answer:") || time.Now().After(deadline) {
			break
		}
	}
	require.NoError(t, err)
	require.Equal(t, 200, res.Status, string(res.Body))
	require.Equal(t, "reserve:hello", string(res.Body))

	// A channel the config never granted is refused BY NAME, with the dialing
	// instance still alive afterwards.
	res, err = r.onCarrying(t.Context(), r.function("dialer"), http.MethodPost, "/dial/somebody-elses", "x")
	require.NoError(t, err)
	require.Equal(t, "no-such-channel:somebody-elses", string(res.Body))
}

// A CHANNEL LANDS ON THE WORKER THAT HAS ITS SERVER HOT, each service on a node of its
// own and two workers holding the deployment. The dialing worker names the server to
// placement by its handle, so the deployment's top worker, the dialer's own, which
// would start the server cold, is passed over for the one holding an instance of it.
func TestAChannelLandsOnTheWorkerWithItsServerHot(t *testing.T) {
	apart := []string{service.Manifests, service.Worker, service.Worker, service.Placement, service.CM,
		storageService.Descriptor.Name, service.Registry, service.PLM, service.Builder, service.Auth}
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies:    len(apart),
		Container: containers.Docker,
		Configure: func(index int, c *instance.Config) { c.Services = []string{apart[index]} },
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	var workers []string
	for _, pid := range u.Pids() {
		if slices.Contains(nodeOf(t, u, pid).Services(), service.Worker) {
			workers = append(workers, pid)
		}
	}
	require.Len(t, workers, 2)
	cloud := publish(t, u, workers, deployed{name: "with/channel/function", host: "reserve.example.com"})
	project := cloud[0].project
	deployment := placements.Deployment(project, "prod")
	server := specs.Handle(project, "prod", cloud[0].idOf(t, "function", "server"))

	advice := placements.New(u.Peers()[0])
	t.Cleanup(func() { advice.Close() })
	holders := func(resource string) []string {
		cs, err := advice.Advise(t.Context(), service.Worker, resource)
		if err != nil {
			return nil
		}
		var out []string
		for _, c := range cs {
			if c.Holds {
				out = append(out, c.Peer.String())
			}
		}
		return out
	}

	// Both workers hold the deployment, each having run the dialer, and placement
	// ranks one of them first: the one a dial naming only the deployment reaches.
	for _, r := range cloud {
		_, err := r.on(t.Context(), r.function("dialer"), http.MethodGet, "/")
		require.NoError(t, err)
	}
	var ranked []string
	require.Eventually(t, func() bool {
		ranked = holders(deployment)
		return len(ranked) == 2
	}, time.Minute, time.Second, "placement never heard both workers hold the deployment")
	byPeer := map[string]*running{workers[0]: cloud[0], workers[1]: cloud[1]}
	top, hot := byPeer[ranked[0]], byPeer[ranked[1]]

	// The server runs on the other worker only, and placement hears it holds it.
	_, err = hot.on(t.Context(), hot.function("server"), http.MethodGet, "/")
	require.NoError(t, err)
	require.Contains(t, hot.node.Instances(), server)
	require.Eventually(t, func() bool {
		return slices.Equal(holders(server), []string{ranked[1]})
	}, time.Minute, time.Second, "placement never heard the server is hot on one worker")

	// The dial, from the deployment's top worker, lands where the server is hot.
	res, err := top.onCarrying(t.Context(), top.function("dialer"), http.MethodPost, "/dial/reserve", "hello")
	require.NoError(t, err)
	require.Equal(t, 200, res.Status, string(res.Body))
	require.Equal(t, "reserve:hello", string(res.Body))
	require.NotContains(t, top.node.Instances(), server, "the dial started the server cold on the dialer's own worker")
}
