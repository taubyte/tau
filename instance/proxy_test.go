package instance

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"
	placements "github.com/taubyte/tau/services/placement"

	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/proxy"
)

// The wiring: a node whose region a deployment is placed in finds its proxies,
// listens, and reports the name in Serving and the socket in Sockets. Moving bytes is
// services/proxy's test.

const (
	proxyResourceID = "93045188-aa64-809f-839d-cfa4d8aa77bb"
	proxyAppID      = "c204cc45-2b5d-8f46-ac76-fff127e1794e"
)

// projectDeclaringAProxy is a compiled project declaring one proxy resource, which
// forwards to one service of the same project.
func projectDeclaringAProxy(change func(map[string]any)) []byte {
	res := map[string]any{
		"name":    "pgwire",
		"service": "postgres",
		"host":    map[string]any{"kind": "generated", "name": "db"},
		"forward": map[string]any{"kind": "service", "name": "db", "port": "pg"},
	}
	if change != nil {
		change(res)
	}

	doc := map[string]any{
		"object": map[string]any{
			"id":   projectID,
			"name": "shop",
			"package": map[string]any{
				imagePackageID: map[string]any{"name": "postgres", "type": "oci",
					"source": map[string]any{"kind": "image", "image": "ghcr.io/acme/postgres:16"}},
			},
			"service": map[string]any{
				proxyAppID: map[string]any{
					"name":    "db",
					"package": map[string]any{"name": imagePackageID},
					"ports":   map[string]any{"pg": map[string]any{"number": 5432}},
				},
			},
			"proxy": map[string]any{proxyResourceID: res},
		},
		"indexes": map[string]any{
			"projects/" + projectID + "/package/postgres/links": []any{
				"branches/main/projects/" + projectID + "/package/" + imagePackageID},
			"projects/" + projectID + "/service/db/links": []any{
				"branches/main/projects/" + projectID + "/service/" + proxyAppID},
			"projects/" + projectID + "/proxy/pgwire/links": []any{
				"branches/main/projects/" + projectID + "/proxy/" + proxyResourceID},
			"generated/" + projectID + "/pgwire/links": []any{
				"branches/main/projects/" + projectID + "/proxy/" + proxyResourceID},
		},
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return raw
}

// proxying is a node that runs a proxy and no worker, a deployment that declares one
// placed in its region.
func proxying(t *testing.T, mn *taupeer.Mocknet, compiled []byte) *composed {
	t.Helper()

	cfg := Config{Services: []string{service.Manifests, service.Placement, service.Proxy}}
	cfg.CloudFqdn = "tau.example.io"

	// A fast sweep, since the deployment is placed after Start and the sweep is what
	// is tested.
	cfg.Sections = map[string]any{service.Proxy: proxy.Config{Sweep: 20 * time.Millisecond}}

	n, _, _, nHas := makeNodeHas(t, mn, cfg)
	require.NoError(t, n.Start(t.Context()))

	hosts := generatedHosts(t, compiled, cfg.CloudFqdn)
	_, err := nHas.manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
		Views: []manifests.View{{Destination: schema.DefaultRegion, Compiled: compiled, Hosts: hosts}},
	})
	require.NoError(t, err)

	return &composed{Instance: n, has: nHas}
}

func TestANodeListensForItsRegionsProxiesAndReportsThem(t *testing.T) {
	mn := peertest.Net(t)
	n := proxying(t, mn, projectDeclaringAProxy(nil))

	require.Eventually(t, func() bool { return len(n.has.proxy.Serving()) == 1 }, 5*time.Second, 20*time.Millisecond,
		"the sweep did not pick up the placed deployment's proxy")

	sock := n.has.proxy.Serving()[0]
	require.Equal(t, "postgres", sock.Protocol)
	require.Equal(t, "tcp", sock.Transport)
	require.NotZero(t, sock.Port, "the kernel allocated one")

	// AND PLACEMENT HEARS OF IT, which is what dns answers the name's port from.
	advice := placements.NewClient(n.HostOf("test"))
	t.Cleanup(func() { advice.Close() })
	require.Eventually(t, func() bool {
		cs, err := advice.Carried(t.Context(), service.Proxy, sock.Host)
		return err == nil && len(cs) == 1 && cs[0].Holds && uint16(cs[0].Port) == sock.Port
	}, 20*time.Second, 20*time.Millisecond, "placement never heard the proxy's port")
}

func TestANodeDoesNotListenForAProxyItCannotServe(t *testing.T) {
	mn := peertest.Net(t)
	n := proxying(t, mn, projectDeclaringAProxy(func(r map[string]any) {
		r["tls"] = map[string]any{"mode": "terminate"}
	}))

	require.Never(t, func() bool { return len(n.has.proxy.Serving()) > 0 }, time.Second, 50*time.Millisecond)

	advice := placements.NewClient(n.HostOf("test"))
	t.Cleanup(func() { advice.Close() })
	cs, err := advice.Carried(t.Context(), service.Proxy, "db.shop.tau.example.io")
	require.NoError(t, err)
	for _, c := range cs {
		require.Zero(t, c.Port, "a port placement was told of")
	}
}

// A proxy needs no worker on its node: it reads its projects from manifests and
// forwards on placement's advice, as a gateway does.
func TestAProxyStartsWithoutAWorkerBesideIt(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Manifests, service.Proxy}})
	require.NoError(t, n.Start(t.Context()))
}

// proxyOf is the proxy n runs.
