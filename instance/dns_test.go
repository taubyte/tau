package instance

import (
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
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifests "github.com/taubyte/tau/services/manifests/client"
	proxyService "github.com/taubyte/tau/services/proxy"
)

// The proxy's port, carried by placement, comes back from a real resolver query.

// serving is a node that runs the whole chain and answers on an ephemeral port,
// because :53 needs a privilege a test does not have.
func serving(t *testing.T, mn *taupeer.Mocknet, compiled []byte, hosts ...string) *composed {
	t.Helper()

	cfg := Config{Services: []string{service.Manifests, service.CM, service.Worker, service.Placement, service.Proxy, service.DNS}}
	cfg.Cloud, cfg.CloudFqdn = "example.com", "tau.example.io"

	// The proxy's sweep is wound down rather than waited out.
	cfg.Sections = map[string]any{
		service.Proxy: proxyService.Config{Sweep: 100 * time.Millisecond},
	}

	n, _, _, handed := makeNodeHas(t, mn, cfg)
	require.NoError(t, n.Start(t.Context()))
	c := &composed{Instance: n, has: handed}
	assignedSrv(t, c)

	// THE HOSTS ARE WHAT TURNS A QUERY INTO A PROJECT. A deploy publishes
	// them beside the object — see services/builder/deploy — and a zone's apex
	// is one of them, which is the only reason dns can find the records an
	// author wrote.
	// AND THE GENERATED ONES, completed exactly as a deploy completes them.
	hosts = append(hosts, generatedHosts(t, compiled, cfg.CloudFqdn)...)
	// Placed in the node's region, as a deploy places it, which is what the proxy
	// listens for.
	_, err := handed.manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: proxyProjectID, Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
		Views: []manifests.View{{Destination: schema.DefaultRegion, Compiled: compiled, Hosts: hosts}},
	})
	require.NoError(t, err)
	return c
}

// generatedHosts is a compiled project's generated names, completed in the default
// region under cloud as a deploy completes them, under the label cm gave it.
func generatedHosts(t *testing.T, compiled []byte, cloud string) []string {
	t.Helper()
	p, err := specs.Load(compiled)
	require.NoError(t, err)
	at := specs.Place{Deployment: "k3x9q2mf", Region: schema.DefaultRegion, Cloud: cloud}
	var hosts []string
	for _, h := range p.Hosts() {
		if h.Generated {
			hosts = append(hosts, h.In(at))
		}
	}
	return hosts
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
	n := serving(t, mn, projectDeclaringAProxy(t, ""))

	require.Eventually(t, func() bool { return len(n.has.proxy.Serving()) == 1 }, 5*time.Second, 20*time.Millisecond)
	sock := n.has.proxy.Serving()[0]
	name := assignedSrv(t, n).GetFqdn()
	require.Equal(t, sock.ID+".srv.tau.example.com", name, "the SRV name is the id under the services zone")

	ask := resolver(t, n)

	// The report has to reach the view first — it is broadcast on a tick.
	var answer *dns.Msg
	require.Eventually(t, func() bool {
		answer = ask(name, dns.TypeSRV)
		return answer.Rcode == dns.RcodeSuccess && len(answer.Answer) == 1
	}, 15*time.Second, 100*time.Millisecond, "no SRV answer at the proxy's SRV name")

	srv := answer.Answer[0].(*dns.SRV)
	require.Equal(t, sock.Port, srv.Port, "the port this node's kernel handed the listener")
	require.Equal(t, dns.Fqdn(name), srv.Target, "the SRV name, whose addresses are the holders'")
	require.NotEmpty(t, answer.Extra, "the target's addresses ride along")
}

func TestTheProxysNameResolvesToTheNodeServingIt(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, projectDeclaringAProxy(t, ""))

	require.Eventually(t, func() bool { return len(n.has.proxy.Serving()) == 1 }, 5*time.Second, 20*time.Millisecond)
	host := n.has.proxy.Serving()[0].Host

	ask := resolver(t, n)
	require.Eventually(t, func() bool {
		reply := ask(host, dns.TypeA)
		return reply.Rcode == dns.RcodeSuccess
	}, 15*time.Second, 100*time.Millisecond, "the proxy's own name does not resolve")
}

// A name in no zone the cloud answers for is not its to answer, and a name of the
// cloud's own nothing serves is unserved, not absent.
func TestANameInNoZoneIsRefusedAndAnUnservedOneIsServfail(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, projectDeclaringAProxy(t, ""))
	ask := resolver(t, n)

	require.Equal(t, dns.RcodeRefused, ask("nothing.example.net", dns.TypeA).Rcode)
	require.Equal(t, dns.RcodeServerFailure, ask("auth.tau.example.com", dns.TypeA).Rcode)
}

func TestANodeRunningDnsAnswersOnItsAddresses(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Manifests, service.DNS}})
	require.NoError(t, n.Start(t.Context()))
	require.Len(t, nHas.dns.Addrs(), 2)
}

func TestADnsNodeSaysWhereItBound(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, projectDeclaringAProxy(t, ""))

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

// The addresses a client is given for a node are its IPs, never multiaddrs.
func TestTheAddressesAClientIsGivenAreIPs(t *testing.T) {
	mn := peertest.Net(t)
	n, h, _ := makeNode(t, mn, Config{Services: []string{service.Manifests}})
	require.NoError(t, n.Start(t.Context()))

	addrs := taupeer.ClientAddresses(n.Host())
	require.NotEmpty(t, addrs, "a node with no address is routed to nowhere")

	for _, a := range addrs {
		require.NotContains(t, a, "/", "a multiaddr is not an address: %q", a)
		require.NotNil(t, net.ParseIP(a), "%q does not parse as an ip", a)
	}

	// And it is the host's own, not an invention.
	require.LessOrEqual(t, len(addrs), len(h.Addrs()))
}

// withZone is a project declaring a zone it owns, and the records in it. The
// service is what the worker is asked to hold — see serving. A zone declares no
// workload of its own.
func withZone(t testing.TB, apex string, records ...string) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml":       projectYAML,
		"/package/image.yaml": imageOf("ghcr.io/acme/postgres:16"),
		"/service/db.yaml":    "id: " + proxyAppID + "\n" + onAnImage(""),
		"/zone/own.yaml":      "id: " + zoneResourceID + "\nfqdn: " + apex + "\nrecords:\n" + quoted(records),
	})
}

const zoneResourceID = "0ce8bbbb-9922-822e-be03-9459185588f3"

func TestAResolverGetsTheRecordsAProjectDeclares(t *testing.T) {
	mn := peertest.Net(t)
	n := serving(t, mn, withZone(t, "example.com",
		"@ 3600 IN MX 10 mail.example.com.",
		"www 300 IN A 1.2.3.4",
	), "example.com")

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
	n := serving(t, mn, withZone(t, "example.com", "a.b.c 300 IN TXT \"deep\""), "example.com")

	reply := resolver(t, n)("a.b.c.example.com", dns.TypeTXT)
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
	require.Equal(t, []string{"deep"}, reply.Answer[0].(*dns.TXT).Txt)
}

// Every public service a node can run that answers a protocol is a name, found by
// that protocol. A private one is not, and one answering none, like the gateway, is
// no peer's to find.
func TestEveryPublicServiceAnsweringAProtocolIsAName(t *testing.T) {
	mn := peertest.Net(t)
	n := &Instance{Node: mockPeer(t, mn), ships: handed(shipped(as{name: "billing", Service: started{}}).Descriptors())}
	got := catalog{n}.PublicServices()
	for _, want := range []string{service.PLM, service.Auth, service.Forge, service.Control} {
		require.Contains(t, got, want)
	}
	for _, private := range []string{service.Worker, service.CM, service.Keyring, service.Manifests, service.DNS} {
		require.NotContains(t, got, private, "a private service is no name")
	}
	require.NotContains(t, got, service.Gateway)
	require.NotContains(t, got, "billing")
}
