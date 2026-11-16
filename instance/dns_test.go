package instance

import (
	"encoding/json"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/stats"
	dnsService "github.com/taubyte/tau/services/dns"
	"github.com/taubyte/tau/services/manifests"
	proxyService "github.com/taubyte/tau/services/proxy"
	statsService "github.com/taubyte/tau/services/stats"
)

// The proxy's port, carried by stats, comes back from a real resolver query.

// serving is a node that runs the whole chain and answers on an ephemeral port,
// because :53 needs a privilege a test does not have.
func serving(t *testing.T, mn *taupeer.Mocknet, compiled []byte, hosts ...string) *composed {
	t.Helper()

	cfg := Config{Services: []string{service.Manifests, service.Worker, service.Stats, service.Placement, service.Proxy, service.DNS}}
	cfg.CloudFqdn = "tau.example.io"

	// Both timers (proxy sweep and stats tick) are wound down rather than waited out.
	cfg.Sections = map[string]any{
		service.Proxy: proxyService.Config{Sweep: 100 * time.Millisecond},
		service.Stats: statsService.Config{Interval: 200 * time.Millisecond},
		service.DNS:   dnsService.Config{NodeZone: "nodes.tau.example.io"},
	}

	n, _, _, handed := makeNodeHas(t, mn, cfg)
	require.NoError(t, n.Start(t.Context()))

	// THE HOSTS ARE WHAT TURNS A QUERY INTO A PROJECT. A deploy publishes
	// them beside the object — see services/plm/deploy — and a zone's apex
	// is one of them, which is the only reason dns can find the records an
	// author wrote.
	// AND THE GENERATED ONES, completed by the zone exactly as a deploy completes them.
	p, err := specs.Load(compiled)
	require.NoError(t, err)
	for _, h := range p.Hosts() {
		if h.Generated {
			hosts = append(hosts, h.Fqdn+"."+cfg.CloudFqdn)
		}
	}
	_, err = handed.manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
	})
	require.NoError(t, err)

	// A deployment is only visible to what this node SERVES once the worker
	// holds it, so it is touched here the way a first request would.
	_, err = handed.worker.Worker().Resolve(t.Context(),
		specs.Address{Project: "shop", Environment: "prod", Kind: "service", Name: "db"})
	require.NoError(t, err)

	return &composed{Instance: n, has: handed}
}

// resolver asks this node's own server, over UDP.
func resolver(t *testing.T, n *composed) func(string, uint16) *dns.Msg {
	t.Helper()

	addrs := n.has.dns.Addrs()
	require.NotEmpty(t, addrs, "the server bound nothing")

	var at string
	for _, a := range addrs {
		if _, ok := a.(*net.UDPAddr); ok {
			at = a.String()
		}
	}
	require.NotEmpty(t, at, "no udp socket")

	return func(name string, qtype uint16) *dns.Msg {
		t.Helper()

		m := new(dns.Msg)
		m.SetQuestion(dns.Fqdn(name), qtype)

		reply, _, err := (&dns.Client{Timeout: 3 * time.Second}).ExchangeContext(t.Context(), m, at)
		require.NoError(t, err)
		return reply
	}
}

func TestAResolverLearnsTheProxysPortOverDns(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, withProxy(nil))

	require.Eventually(t, func() bool { return len(n.has.proxy.Serving()) == 1 }, 5*time.Second, 20*time.Millisecond)
	sock := n.has.proxy.Serving()[0]

	ask := resolver(t, n)

	// The report has to reach the view first — it is broadcast on a tick.
	var answer *dns.Msg
	require.Eventually(t, func() bool {
		answer = ask("_postgres._tcp."+sock.Host, dns.TypeSRV)
		return answer.Rcode == dns.RcodeSuccess && len(answer.Answer) == 1
	}, 15*time.Second, 100*time.Millisecond, "no SRV answer for the proxy's name")

	srv := answer.Answer[0].(*dns.SRV)
	require.Equal(t, sock.Port, srv.Port, "the port this node's kernel handed the listener")
	require.NotEmpty(t, srv.Target, "an SRV target is a name, and something has to resolve it")

	// AND THAT NAME RESOLVES, which is the half an SRV record cannot do itself.
	require.Contains(t, srv.Target, ".nodes.tau.example.io.")
	require.NotEmpty(t, answer.Extra, "the target's addresses ride along")
}

func TestTheProxysNameResolvesToTheNodeServingIt(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, withProxy(nil))

	require.Eventually(t, func() bool { return len(n.has.proxy.Serving()) == 1 }, 5*time.Second, 20*time.Millisecond)
	host := n.has.proxy.Serving()[0].Host

	ask := resolver(t, n)
	require.Eventually(t, func() bool {
		reply := ask(host, dns.TypeA)
		return reply.Rcode == dns.RcodeSuccess
	}, 15*time.Second, 100*time.Millisecond, "the proxy's own name does not resolve")
}

func TestANameNothingServesIsServfail(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, withProxy(nil))
	ask := resolver(t, n)

	require.Equal(t, dns.RcodeServerFailure, ask("nothing.example.com", dns.TypeA).Rcode)
}

func TestANodeRunningDnsAnswersOnItsAddresses(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Manifests, service.Stats, service.DNS}})
	require.NoError(t, n.Start(t.Context()))
	require.Len(t, nHas.dns.Addrs(), 2)
}

func TestADnsNodeSaysWhereItBound(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, withProxy(nil))

	addrs := n.has.dns.Addrs()
	require.Len(t, addrs, 2, "udp and tcp, always: a truncated answer is retried over tcp")

	for _, a := range addrs {
		_, port, err := net.SplitHostPort(a.String())
		require.NoError(t, err)
		n, err := strconv.Atoi(port)
		require.NoError(t, err)
		require.NotZero(t, n)
	}
}

func TestTheReportCarriesAddressesAndNotMultiaddrs(t *testing.T) {
	mn := peertest.Net(t)
	n, h, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Manifests, service.Stats}})
	require.NoError(t, n.Start(t.Context()))

	snap := reported(t, nHas.stats, n, func(stats.Node) bool { return true })
	require.NotEmpty(t, snap.Addresses, "a node that reports nowhere is routed to nowhere")

	for _, a := range snap.Addresses {
		require.NotContains(t, a, "/", "a multiaddr is not an address: %q", a)
		require.NotNil(t, net.ParseIP(a), "%q does not parse as an ip", a)
	}

	// And it is the host's own, not an invention.
	require.LessOrEqual(t, len(snap.Addresses), len(h.Addrs()))
}

// withZone is a project declaring a zone it owns, and the records in it.
func withZone(apex string, records []any) []byte {
	doc := map[string]any{
		"object": map[string]any{
			"id":   projectID,
			"name": "shop",
			// The service is what the worker is asked to hold — see
			// serving. A zone declares no workload of its own.
			"package": map[string]any{
				imagePackageID: map[string]any{"name": "postgres", "type": "oci",
					"source": map[string]any{"kind": "image", "image": "ghcr.io/acme/postgres:16"}},
			},
			"service": map[string]any{
				proxyAppID: map[string]any{
					"name":    "db",
					"package": map[string]any{"name": imagePackageID},
				},
			},
			"zone": map[string]any{
				zoneResourceID: map[string]any{"name": "own", "fqdn": apex, "records": records},
			},
		},
		"indexes": map[string]any{
			"projects/" + projectID + "/package/postgres/links": []any{
				"branches/main/projects/" + projectID + "/package/" + imagePackageID},
			"projects/" + projectID + "/service/db/links": []any{
				"branches/main/projects/" + projectID + "/service/" + proxyAppID},
			"projects/" + projectID + "/zone/own/links": []any{
				"branches/main/projects/" + projectID + "/zone/" + zoneResourceID},
		},
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return raw
}

const zoneResourceID = "QmU1Vy6xqpYjRFFZqucyZULup6svHhsajomz71zWnSz9gk"

func TestAResolverGetsTheRecordsAProjectDeclares(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, withZone("example.com", []any{
		"@ 3600 IN MX 10 mail.example.com.",
		"www 300 IN A 1.2.3.4",
	}), "example.com")

	ask := resolver(t, n)

	mx := ask("example.com", dns.TypeMX)
	require.Equal(t, dns.RcodeSuccess, mx.Rcode)
	require.Len(t, mx.Answer, 1)
	require.Equal(t, "mail.example.com.", mx.Answer[0].(*dns.MX).Mx)

	a := ask("www.example.com", dns.TypeA)
	require.Len(t, a.Answer, 1)
	require.Equal(t, "1.2.3.4", a.Answer[0].(*dns.A).A.String())
}

func TestANameDeepInAZoneFindsIt(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, withZone("example.com", []any{"a.b.c 300 IN TXT \"deep\""}), "example.com")

	reply := resolver(t, n)("a.b.c.example.com", dns.TypeTXT)
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
	require.Equal(t, []string{"deep"}, reply.Answer[0].(*dns.TXT).Txt)
}

// Every service a node can run that answers a protocol is a name, found by that
// protocol; one answering none, like the gateway, is no peer's to find.
func TestEveryServiceAnsweringAProtocolIsAName(t *testing.T) {
	mn := peertest.Net(t)
	n := &Instance{Node: mockPeer(t, mn), ships: shipped(as{name: "billing", Service: started{}})}
	got := catalog{n}.ServiceProtocols()
	for _, want := range []string{service.Worker, service.PLM, service.Auth, service.CM, service.Keyring} {
		require.NotEmpty(t, got[want], want)
	}
	require.NotContains(t, got, service.Gateway)
	require.NotContains(t, got, "billing")
}
