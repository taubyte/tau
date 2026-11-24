package dns

import (
	"net/netip"
	"testing"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
)

// The cloud's services, by name and the protocol discovery finds each by. The cloud
// is servicetest's, so they are named under tau.servicetest.
var catalog = names{"build": "/test/build/v1", "auth": "/test/auth/v1"}

// servicesService is dns over r on l, beside a node running build that announces
// 203.0.113.7 beside the address the network gave it, and the node it runs on.
func servicesService(t *testing.T, l *lan, r *cloud, cfg hostConfig) (*Service, *servicetest.Instance, *servicetest.Instance) {
	t.Helper()
	builder := l.serving(t, catalog["build"])
	s, in := l.dns(t, r, cfg, catalog)
	announced(in, builder.ID(), "203.0.113.7")
	return s, in, builder
}

// v6 is the IPv6 addresses in knows for p.
func v6(in *servicetest.Instance, p *servicetest.Instance) []string {
	var out []string
	for _, a := range taupeer.ClientAddressesOf(in.Host(), p.ID()) {
		if ip, err := netip.ParseAddr(a); err == nil && !ip.Unmap().Is4() {
			out = append(out, ip.String())
		}
	}
	return out
}

func TestAServiceIsAnsweredWithTheNodesRunningIt(t *testing.T) {
	s, in, builder := servicesService(t, newLAN(t), &cloud{}, hostConfig{})

	reply := s.Answer(query("Build.tau.servicetest", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "203.0.113.7", reply.Answer[0].(*dns.A).A.String())

	reply = s.Answer(query("build.tau.servicetest", dns.TypeAAAA))
	var got []string
	for _, rr := range reply.Answer {
		got = append(got, rr.(*dns.AAAA).AAAA.String())
	}
	require.ElementsMatch(t, v6(in, builder), got, "the addresses it announced")

	// Another type at a service's name exists and holds nothing.
	reply = s.Answer(query("build.tau.servicetest", dns.TypeMX))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer)
}

func TestAKnownServiceNobodyRunsIsSERVFAIL(t *testing.T) {
	s, _, _ := servicesService(t, newLAN(t), &cloud{}, hostConfig{})
	require.Equal(t, dns.RcodeServerFailure, s.Answer(query("auth.tau.servicetest", dns.TypeA)).Rcode)
}

func TestAnUnknownServiceIsNXDOMAIN(t *testing.T) {
	s, _, _ := servicesService(t, newLAN(t), &cloud{}, hostConfig{})
	reply := s.Answer(query("patrick.tau.servicetest", dns.TypeA))
	require.Equal(t, dns.RcodeNameError, reply.Rcode)
	require.Empty(t, reply.Answer)
}

func TestAnUnknownLabelBesideGeneratedNamesIsAnOrgLabel(t *testing.T) {
	l := newLAN(t)
	published(t, l, "api.shop.prod.acme.tau.servicetest")
	s, _, _ := servicesService(t, l, gateways, hostConfig{CloudFqdn: "tau.servicetest"})

	// The service still wins its name...
	require.Equal(t, "203.0.113.7", s.Answer(query("build.tau.servicetest", dns.TypeA)).Answer[0].(*dns.A).A.String())
	// ...and a label that is none is an empty non-terminal, never NXDOMAIN.
	reply := s.Answer(query("acme.tau.servicetest", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer)
	// Generated names below are answered as before.
	require.Len(t, s.Answer(query("api.shop.prod.acme.tau.servicetest", dns.TypeA)).Answer, 2)
}

func TestNamesThatAreNotOneLabelUnderTheZoneAreNotServices(t *testing.T) {
	s, _, _ := servicesService(t, newLAN(t), &cloud{}, hostConfig{})
	// The apex and a name outside are routed as any other name, which nothing
	// reports.
	for _, name := range []string{"tau.servicetest", "build.servicetest"} {
		require.Equal(t, dns.RcodeServerFailure, s.Answer(query(name, dns.TypeA)).Rcode, name)
	}
	// Below a service nothing is named: absent, not unserved.
	require.Equal(t, dns.RcodeNameError, s.Answer(query("x.build.tau.servicetest", dns.TypeA)).Rcode)
}

// Generated names in a zone under the services' are the generated answerer's,
// however deep.
func TestGeneratedNamesUnderTheServicesZoneAreTheirs(t *testing.T) {
	l := newLAN(t)
	published(t, l, "api.shop.prod.acme.g.tau.servicetest")
	s, _, _ := servicesService(t, l, gateways, hostConfig{CloudFqdn: "g.tau.servicetest"})

	require.Len(t, s.Answer(query("api.shop.prod.acme.g.tau.servicetest", dns.TypeA)).Answer, 2)
	require.Equal(t, dns.RcodeNameError, s.Answer(query("x.build.tau.servicetest", dns.TypeA)).Rcode)
	require.Equal(t, dns.RcodeNameError, s.Answer(query("nope.tau.servicetest", dns.TypeA)).Rcode)
}

func TestAServicesZoneNeedsBothParts(t *testing.T) {
	require.Nil(t, servicesIn("", map[string]protocol.ID{"auth": "auth"}))
	require.Nil(t, servicesIn("tau.example.io", nil))
	require.Equal(t, &Services{Zone: "tau.example.io", Protocols: map[string]protocol.ID{"auth": "auth"}}, servicesIn("Tau.Example.io.", map[string]protocol.ID{"auth": "auth"}))
}
