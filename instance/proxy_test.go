package instance

import (
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"
	placements "github.com/taubyte/tau/services/placement/client"

	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	cmclient "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/proxy"
)

// The wiring: a node whose region a deployment is placed in finds its proxies,
// listens, and reports the name in Serving and the socket in Sockets. Moving bytes is
// services/proxy's test.

const (
	proxyProjectID  = "09b83a85-a957-8020-b4be-3f4bc085572b"
	proxyResourceID = "93045188-aa64-809f-839d-cfa4d8aa77bb"
	proxyAppID      = "c204cc45-2b5d-8f46-ac76-fff127e1794e"
)

// assignedSrv is the SRV name cm on n gives the proxy, assigned as a deploy assigns
// it, once cm can.
func assignedSrv(t *testing.T, n *composed) *cmv1.SrvName {
	t.Helper()
	srv := cmclient.New(n.Node).Srv()
	t.Cleanup(func() { srv.Close() })
	ref := &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: proxyProjectID, Environment: "prod"}, Resource: proxyResourceID}
	var name *cmv1.SrvName
	require.Eventually(t, func() bool {
		var err error
		name, err = srv.Assign(t.Context(), ref)
		return err == nil
	}, 30*time.Second, 100*time.Millisecond, "cm never gave the proxy its SRV id")
	return name
}

// projectDeclaringAProxy is a compiled project declaring one proxy resource, which
// forwards to one service of the same project, with the documents beside it, by
// path.
func projectDeclaringAProxy(t testing.TB, tls string, beside ...string) []byte {
	t.Helper()
	docs := map[string]string{
		"/project.yaml":       projectYAML,
		"/package/image.yaml": imageOf("ghcr.io/acme/postgres:16"),
		"/service/db.yaml":    "id: " + proxyAppID + "\n" + onAnImage("ports:\n    pg:\n        number: 5432\n"),
		"/proxy/pgwire.yaml": "id: " + proxyResourceID + "\nservice: postgres\n" +
			"forward:\n    service:\n        name: db\n        port: pg\n" + tls,
	}
	for i := 0; i+1 < len(beside); i += 2 {
		docs[beside[i]] = beside[i+1]
	}
	return compiledFrom(t, docs)
}

// proxying is a node that runs a proxy and no worker, a deployment that declares one
// placed in its region.
func proxying(t *testing.T, mn *taupeer.Mocknet, compiled []byte) *composed {
	t.Helper()

	cfg := Config{Services: []string{service.Manifests, service.CM, service.Placement, service.Proxy}}
	cfg.CloudFqdn = "tau.example.io"

	// A fast sweep, since the deployment is placed after Start and the sweep is what
	// is tested.
	cfg.Sections = map[string]any{service.Proxy: proxy.Config{Sweep: 20 * time.Millisecond}}

	n, _, _, nHas := makeNodeHas(t, mn, cfg)
	require.NoError(t, n.Start(t.Context()))
	c := &composed{Instance: n, has: nHas}
	assignedSrv(t, c)

	hosts := generatedHosts(t, compiled, cfg.CloudFqdn)
	_, err := nHas.manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: proxyProjectID, Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
		Views: []manifests.View{{Destination: schema.DefaultRegion, Compiled: compiled, Hosts: hosts}},
	})
	require.NoError(t, err)
	return c
}

func TestANodeListensForItsRegionsProxiesAndReportsThem(t *testing.T) {
	mn := peertest.Net(t)
	n := proxying(t, mn, projectDeclaringAProxy(t, ""))

	require.Eventually(t, func() bool { return len(n.has.proxy.Serving()) == 1 }, 5*time.Second, 20*time.Millisecond,
		"the sweep did not pick up the placed deployment's proxy")

	sock := n.has.proxy.Serving()[0]
	require.Equal(t, "postgres", sock.Protocol)
	require.Equal(t, "tcp", sock.Transport)
	require.NotZero(t, sock.Port, "the kernel allocated one")
	require.Equal(t, assignedSrv(t, n).GetId(), sock.ID, "the SRV id cm gave it")

	// AND PLACEMENT HEARS OF IT, under its SRV id, which dns answers its port at, and
	// under its name, which dns answers its addresses for.
	advice := placements.New(n.Node)
	t.Cleanup(func() { advice.Close() })
	for _, resource := range []string{sock.ID, sock.Host} {
		require.Eventually(t, func() bool {
			cs, err := advice.Carried(t.Context(), service.Proxy, resource)
			return err == nil && len(cs) == 1 && cs[0].Holds && uint16(cs[0].Port) == sock.Port
		}, 20*time.Second, 20*time.Millisecond, "placement never heard the proxy's port under %s", resource)
	}
}

// unservable is compiled with its proxy changed into one no cloud serves as declared,
// refused at bind: STARTTLS on a service whose opening a proxy does not speak. The
// compile refuses that, so only an object changed after it carries one.
func unservable(t *testing.T, compiled []byte) []byte {
	t.Helper()
	doc := new(pb.Compiled)
	require.NoError(t, doc.UnmarshalVT(compiled))
	doc.Object.Proxy[proxyResourceID].Service = "http"
	b, err := specs.Encode(doc)
	require.NoError(t, err)
	return b
}

func TestANodeDoesNotListenForAProxyItCannotServe(t *testing.T) {
	mn := peertest.Net(t)
	n := proxying(t, mn, unservable(t, projectDeclaringAProxy(t, "tls:\n    mode: starttls\n    default: given\n",
		"/certificate/given.yaml", "names: [db.shop.example.com]\nsource: provided\n")))

	require.Never(t, func() bool { return len(n.has.proxy.Serving()) > 0 }, time.Second, 50*time.Millisecond)

	advice := placements.New(n.Node)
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
