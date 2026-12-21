package dns

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	proxyclient "github.com/taubyte/tau/services/proxy/client"
)

// A name a proxy holds a socket for is answered with that proxy's addresses, and
// its SRV with the socket's port, on placement's advice (D34); a proxy not holding
// it answers nothing at it.
func TestANameIsAnsweredOnPlacementsAdvice(t *testing.T) {
	holder, other := peerOfRow(t, "holder"), peerOfRow(t, "other")
	c := &cloud{}
	s, _ := newLAN(t).dns(t, c, hostConfig{})
	c.placement.Set(proxyclient.Name, "db.shop.example.com", placements.Advice{Carriers: 1, Candidates: []placements.Candidate{
		{Peer: holder, Holds: true, Room: 0.9, Addresses: []string{"203.0.113.7"}, Port: 40001, Protocol: "postgres", Transport: "tcp"},
		{Peer: holder, Holds: true, Room: 0.9, Addresses: []string{"203.0.113.7"}, Port: 40002, Protocol: "https", Transport: "tcp"},
		{Peer: other, Room: 1, Addresses: []string{"203.0.113.8"}},
	}})

	reply := s.Answer(query("db.shop.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1, "a proxy not holding the name was answered")
	require.Equal(t, "203.0.113.7", reply.Answer[0].(*dns.A).A.String())

	reply = s.Answer(query("_postgres._tcp.db.shop.example.com", dns.TypeSRV))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, uint16(40001), reply.Answer[0].(*dns.SRV).Port)
}

// A generated name nobody holds a socket for is answered by the gateways, those
// holding its certificate first; placement out, nothing answers it.
func TestAGeneratedNameIsAnsweredByItsGatewaysFirst(t *testing.T) {
	warm, cold := peerOfRow(t, "warm"), peerOfRow(t, "cold")
	nodes := nodesOf([]placements.Candidate{
		{Peer: warm, Holds: true, Addresses: []string{"203.0.113.1"}},
		{Peer: cold, Addresses: []string{"203.0.113.2"}},
	}, "shop.example.com", false)
	require.Equal(t, []string{warm.String(), cold.String()}, []string{nodes[0].Peer, nodes[1].Peer})
	require.Empty(t, nodes[0].Sockets, "a certificate is not a socket")

	c := &cloud{err: errors.New("placement is out")}
	s, _ := newLAN(t).dns(t, c, hostConfig{})
	require.Empty(t, s.gateways(t.Context(), "shop.example.com", "gateway"), "placement out, nothing answers")
	require.Empty(t, s.served(t.Context(), "shop.example.com"))

	c.placement.Fail(nil)
	c.placement.Set("gateway", "shop.example.com", placements.Advice{Carriers: 1, Candidates: []placements.Candidate{{Peer: warm, Holds: true}}})
	require.Eventually(t, func() bool {
		got := s.gateways(t.Context(), "shop.example.com", "gateway")
		return len(got) == 1 && got[0].Peer == warm.String()
	}, 10*time.Second, 10*time.Millisecond)
}

// assigning is the deployments placed in dns's region, or why they cannot be listed.
type assigning struct {
	deployments []manifests.Assignment
	err         error
}

func (a assigning) Assigned(context.Context) ([]manifests.Assignment, error) {
	return a.deployments, a.err
}

// compiledProjects is the compiled project of each deployment that can be read.
type compiledProjects map[string]*specs.Project

func (c compiledProjects) At(_ context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error) {
	p, ok := c[at.String()]
	if !ok {
		return nil, manifests.Pointer{}, errors.New("unreadable")
	}
	return p, manifests.Pointer{}, nil
}

// dns tells placement the zones it holds, the cloud's own always and those the
// deployments placed in its region declare, and the queries it is answering; a
// deployment whose project it cannot read holds no zone, and a region it cannot
// list holds the cloud's alone.
func TestDnsReportsTheZonesItHolds(t *testing.T) {
	s := &Service{}
	s.handling.Add(4)
	n := servicetest.As(servicetest.New(t, peertest.Net(t)), Name)
	proj, err := specs.Load(compiledWith(t, zoneOf("shop.example.org", "")))
	require.NoError(t, err)
	in := region{
		assigned: assigning{deployments: []manifests.Assignment{{Project: projectID, Environment: "prod"}, {Project: "gone", Environment: "prod"}}},
		projects: compiledProjects{projectID + "/prod": proj},
	}
	got := reporting{s: s, h: n, cloud: []string{"tau.example.com", "", "example.com"}, region: in}.Report()
	require.Equal(t, 1.0, got.Room)
	require.Equal(t, uint64(4), got.Handling)
	require.Equal(t, []placements.Placement{{Resource: "example.com"}, {Resource: "shop.example.org"}, {Resource: "tau.example.com"}}, got.Placements)

	in.assigned = assigning{err: errors.New("manifests unreachable")}
	got = reporting{s: s, h: n, cloud: []string{"tau.example.com"}, region: in}.Report()
	require.Equal(t, []placements.Placement{{Resource: "tau.example.com"}}, got.Placements)
	require.Len(t, reporting{s: s, h: n}.Report().Placements, 0)
}

// dns reports itself to placement as it runs.
func TestDnsReportsToPlacement(t *testing.T) {
	c := &cloud{}
	newLAN(t).dns(t, c, hostConfig{CloudFqdn: "tau.example.io"})
	require.Eventually(t, func() bool { return len(c.placement.Updates(Name)) > 0 }, 10*time.Second, 10*time.Millisecond)
	var held []string
	for _, p := range c.placement.Updates(Name)[0].GetPlacements() {
		held = append(held, p.GetResource())
	}
	require.Equal(t, []string{"tau.example.io", "tau.servicetest"}, held, "the cloud's own zones, which every dns node holds")
}
