package dns

import (
	"errors"
	"maps"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

// The cloud's services clients reach at their name. The cloud is servicetest's, so
// they are named under tau.servicetest.
var catalog = names{"build", "auth"}

// builders is the nodes reporting build, the least loaded first, and where clients
// reach each, as placement advises them.
var builders = []node{
	{Peer: "idle", Load: 0.1, Addresses: []string{"203.0.113.7", "2001:db8::7"}},
	{Peer: "busy", Load: 0.8, Addresses: []string{"203.0.113.8"}},
}

// servicesService is dns over c on l, placement advising builders for build's name
// beside what c says.
func servicesService(t *testing.T, l *lan, c *cloud, cfg hostConfig) (server, *cloud) {
	t.Helper()
	nodes := maps.Clone(c.nodes)
	if nodes == nil {
		nodes = map[string][]node{}
	}
	nodes["build"] = builders
	r := &cloud{nodes: nodes, srv: c.srv, err: c.err}
	s, _ := l.dns(t, r, cfg, catalog)
	return s, r
}

func TestAServiceIsAnsweredWithTheNodesPlacementAdvises(t *testing.T) {
	s, r := servicesService(t, newLAN(t), &cloud{}, hostConfig{})

	reply := s.ask(t, query("Build.tau.servicetest", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 2)
	require.Equal(t, "203.0.113.7", reply.Answer[0].(*dns.A).A.String(), "the least loaded first")
	require.Equal(t, "203.0.113.8", reply.Answer[1].(*dns.A).A.String())
	require.Equal(t, "build.tau.servicetest", r.asked(), "placement is asked about the service's own name")

	reply = s.ask(t, query("build.tau.servicetest", dns.TypeAAAA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "2001:db8::7", reply.Answer[0].(*dns.AAAA).AAAA.String())

	// Another type at a service's name exists, holds nothing, and asks nobody.
	asked := len(r.placement.Asked())
	reply = s.ask(t, query("build.tau.servicetest", dns.TypeMX))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer)
	require.Len(t, r.placement.Asked(), asked)
}

func TestAKnownServiceNobodyReportsIsSERVFAIL(t *testing.T) {
	s, _ := servicesService(t, newLAN(t), &cloud{}, hostConfig{})
	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query("auth.tau.servicetest", dns.TypeA)).Rcode)
}

func TestAServicePlacementCannotBeAskedAboutIsSERVFAIL(t *testing.T) {
	s, _ := servicesService(t, newLAN(t), &cloud{err: errors.New("placement is out")}, hostConfig{})
	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query("build.tau.servicetest", dns.TypeA)).Rcode)
}

func TestAnUnknownServiceIsNXDOMAIN(t *testing.T) {
	s, _ := servicesService(t, newLAN(t), &cloud{}, hostConfig{})
	reply := s.ask(t, query("patrick.tau.servicetest", dns.TypeA))
	require.Equal(t, dns.RcodeNameError, reply.Rcode)
	require.Empty(t, reply.Answer)
}

func TestAnUnknownLabelBesideGeneratedNamesIsADeploymentLabel(t *testing.T) {
	l := newLAN(t)
	published(t, l, "api.k3x9q2mf.tau.servicetest")
	s, _ := servicesService(t, l, gateways, hostConfig{CloudFqdn: "tau.servicetest"})

	// The service still wins its name...
	build := s.ask(t, query("build.tau.servicetest", dns.TypeA)).Answer
	require.NotEmpty(t, build)
	require.Equal(t, "203.0.113.7", build[0].(*dns.A).A.String())
	// ...and a label that is none is an empty non-terminal, never NXDOMAIN.
	reply := s.ask(t, query("k3x9q2mf.tau.servicetest", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer)
	// Generated names below are answered as before.
	require.Len(t, s.ask(t, query("api.k3x9q2mf.tau.servicetest", dns.TypeA)).Answer, 2)
}

func TestNamesThatAreNotOneLabelUnderTheZoneAreNotServices(t *testing.T) {
	l := newLAN(t)
	published(t, l)
	s, _ := servicesService(t, l, &cloud{}, hostConfig{})
	// The apex exists and holds nothing; a name beside the zone is not this server's.
	apex := s.ask(t, query("tau.servicetest", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, apex.Rcode)
	require.Empty(t, apex.Answer)
	require.Equal(t, dns.RcodeRefused, s.ask(t, query("build.servicetest", dns.TypeA)).Rcode)
	// Below a service nothing is named: absent, not unserved.
	require.Equal(t, dns.RcodeNameError, s.ask(t, query("x.build.tau.servicetest", dns.TypeA)).Rcode)
}

// Generated names in a zone under the services' are the generated answerer's,
// however deep.
func TestGeneratedNamesUnderTheServicesZoneAreTheirs(t *testing.T) {
	l := newLAN(t)
	published(t, l, "api.k3x9q2mf.g.tau.servicetest")
	s, _ := servicesService(t, l, gateways, hostConfig{CloudFqdn: "g.tau.servicetest"})

	require.Len(t, s.ask(t, query("api.k3x9q2mf.g.tau.servicetest", dns.TypeA)).Answer, 2)
	require.Equal(t, dns.RcodeNameError, s.ask(t, query("x.build.tau.servicetest", dns.TypeA)).Rcode)
	require.Equal(t, dns.RcodeNameError, s.ask(t, query("nope.tau.servicetest", dns.TypeA)).Rcode)
}

func TestAServicesZoneNeedsBothParts(t *testing.T) {
	require.Nil(t, servicesIn("", []string{"auth"}))
	require.Nil(t, servicesIn("tau.example.io", nil))
	require.Equal(t, &Services{Zone: "tau.example.io", Names: []string{"auth", "build"}},
		servicesIn("Tau.Example.io.", []string{"build", "auth", "build"}), "sorted, once each")
}
