package dns

import (
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
)

// published is l with manifests on it, holding a project that answers on hosts.
func published(t *testing.T, l *lan, hosts ...string) {
	t.Helper()
	manifeststest.Serve(t, l.instance(t)).Publish(t, manifests.Publication{
		Project: projectID, Environment: "prod", Revision: 1, Compiled: compiledWith(t, zoneOf("unused.example.com", "")), Hosts: hosts,
	})
}

// generatedService is dns over r in the cloud's zone tau.example.io, with manifests
// naming hosts.
func generatedService(t *testing.T, r *cloud, hosts ...string) *Service {
	t.Helper()
	l := newLAN(t)
	published(t, l, hosts...)
	s, _ := l.dns(t, r, hostConfig{CloudFqdn: "Tau.Example.io."})
	return s
}

var gateways = serving("gateway",
	node{Peer: "g1", Addresses: []string{"203.0.113.1", "2001:db8::1"}},
	node{Peer: "g2", Addresses: []string{"203.0.113.2"}},
)

func TestAPublishedGeneratedNameIsAnsweredWithEveryGateway(t *testing.T) {
	s := generatedService(t, gateways, "api.k3x9q2mf.tau.example.io")

	reply := s.Answer(query("API.k3x9q2mf.tau.example.io", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 2)
	require.Equal(t, "203.0.113.1", reply.Answer[0].(*dns.A).A.String())
	require.Equal(t, uint32(DefaultTTL.Seconds()), reply.Answer[0].Header().Ttl)

	reply = s.Answer(query("api.k3x9q2mf.tau.example.io", dns.TypeAAAA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "2001:db8::1", reply.Answer[0].(*dns.AAAA).AAAA.String())

	// Another type at a published name exists and holds nothing.
	reply = s.Answer(query("api.k3x9q2mf.tau.example.io", dns.TypeMX))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer)
}

func TestAPublishedGeneratedNameANodeServesByNameIsAnsweredByThatNode(t *testing.T) {
	r := serving("gateway", node{Peer: "g1", Addresses: []string{"203.0.113.1"}})
	r.nodes["db.k3x9q2mf.tau.example.io"] = []node{{Peer: "x1", Addresses: []string{"203.0.113.9"}}}
	s := generatedService(t, r, "db.k3x9q2mf.tau.example.io", "api.k3x9q2mf.tau.example.io")

	reply := s.Answer(query("db.k3x9q2mf.tau.example.io", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1, "the proxy serving it, and not every gateway")
	require.Equal(t, "203.0.113.9", reply.Answer[0].(*dns.A).A.String())

	reply = s.Answer(query("api.k3x9q2mf.tau.example.io", dns.TypeA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "203.0.113.1", reply.Answer[0].(*dns.A).A.String(), "a name nobody reports by name is the gateways'")
}

func TestAGeneratedNameNobodyPublishedIsNXDOMAIN(t *testing.T) {
	s := generatedService(t, gateways, "api.k3x9q2mf.tau.example.io")
	for _, unpublished := range []string{"typo.k3x9q2mf.tau.example.io", "api.other123.tau.example.io", "deeper.api.k3x9q2mf.tau.example.io"} {
		reply := s.Answer(query(unpublished, dns.TypeA))
		require.Equal(t, dns.RcodeNameError, reply.Rcode, unpublished)
		require.Empty(t, reply.Answer, unpublished)
	}
}

// A deployment's own domain sits above its names, so it is never NXDOMAIN; the
// config may use it as it is, and published there, it is answered.
func TestANameAboveAGeneratedOneIsNeverNXDOMAIN(t *testing.T) {
	s := generatedService(t, gateways, "api.k3x9q2mf.tau.example.io")
	for _, above := range []string{"k3x9q2mf.tau.example.io", "other123.tau.example.io"} {
		reply := s.Answer(query(above, dns.TypeA))
		require.Equal(t, dns.RcodeSuccess, reply.Rcode, above)
		require.Empty(t, reply.Answer, above)
	}

	s = generatedService(t, gateways, "k3x9q2mf.tau.example.io")
	require.Len(t, s.Answer(query("k3x9q2mf.tau.example.io", dns.TypeA)).Answer, 2)
}

// A named region is one label more, so a name of two labels under the cloud is
// still above a generated one there.
func TestARegionIsOneLabelMoreAboveAGeneratedName(t *testing.T) {
	require.Equal(t, GeneratedDepth+1, generatedIn("tau.example.io", "eu", nil, "gateway").Depth)
	require.Equal(t, GeneratedDepth, generatedIn("tau.example.io", schema.DefaultRegion, nil, "gateway").Depth)
	require.Equal(t, GeneratedDepth, generatedIn("tau.example.io", "", nil, "gateway").Depth)
}

func TestAPublishedNameWithNoGatewayIsSERVFAIL(t *testing.T) {
	s := generatedService(t, &cloud{}, "api.k3x9q2mf.tau.example.io")
	require.Equal(t, dns.RcodeServerFailure, s.Answer(query("api.k3x9q2mf.tau.example.io", dns.TypeA)).Rcode)
}

// With no manifests on the network the register cannot be asked, which says nothing
// about the name.
func TestARegisterThatCannotBeAskedIsSERVFAIL(t *testing.T) {
	s, _ := newLAN(t).dns(t, gateways, hostConfig{CloudFqdn: "tau.example.io"})
	require.Equal(t, dns.RcodeServerFailure, s.Answer(query("api.k3x9q2mf.tau.example.io", dns.TypeA)).Rcode)
}

// The zone's apex exists and is no generated name; a name beside the zone is not
// this server's, whatever a node reports serving there.
func TestTheCloudZonesApexExistsAndANameBesideItIsRefused(t *testing.T) {
	r := serving("shop.example.com", node{Peer: "w", Addresses: []string{"198.51.100.1"}})
	r.nodes["gateway"] = gateways.nodes["gateway"]
	l := newLAN(t)
	published(t, l)
	s, _ := l.dns(t, r, hostConfig{CloudFqdn: "tau.example.io"})

	apex := s.Answer(query("tau.example.io", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, apex.Rcode)
	require.Empty(t, apex.Answer)
	for _, beside := range []string{"shop.example.com", "xtau.example.io"} {
		require.Equal(t, dns.RcodeRefused, s.Answer(query(beside, dns.TypeA)).Rcode, beside)
	}
}

func TestCAAStillAnswersUnderTheCloudZone(t *testing.T) {
	l := newLAN(t)
	published(t, l)
	s, _ := l.dns(t, gateways, hostConfig{CloudFqdn: "tau.example.io", Config: Config{CAA: []CAA{{Zone: "tau.example.io", Issuer: "letsencrypt.org"}}}})
	reply := s.Answer(query("typo.k3x9q2mf.tau.example.io", dns.TypeCAA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
}

func TestAGeneratedZoneNeedsAZone(t *testing.T) {
	require.Nil(t, generatedIn(".", "", nil, "gateway"))
	require.Equal(t, &Generated{Zone: "tau.example.io", Service: "gateway", Depth: GeneratedDepth}, generatedIn("Tau.Example.io.", "", nil, "gateway"))
}
