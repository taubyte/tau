package dns

import (
	"context"
	"errors"
	"testing"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/dns/zone"
	"github.com/taubyte/tau/services/manifests"
	placements "github.com/taubyte/tau/services/placement"
	"github.com/taubyte/tau/services/proxy"
	"github.com/taubyte/tau/services/worker/engine"
)

// advised is placement answering per service, or failing.
type advised struct {
	by  map[string][]placements.Candidate
	err error
}

func (a advised) Advise(_ context.Context, service, _ string) ([]placements.Candidate, error) {
	return a.by[service], a.err
}

// Carried is the first node's candidates: placement using one proxy for a name.
func (a advised) Carried(_ context.Context, service, _ string) ([]placements.Candidate, error) {
	var out []placements.Candidate
	for _, c := range a.by[service] {
		if len(out) > 0 && c.Peer != out[0].Peer {
			break
		}
		out = append(out, c)
	}
	return out, a.err
}

func peerID(t *testing.T) libp2ppeer.ID {
	t.Helper()
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	return p.ID()
}

// A name a proxy holds a socket for is answered with that proxy's addresses, and
// its SRV with the socket's port, on placement's advice (D34); a proxy not holding
// it answers nothing at it.
func TestANameIsAnsweredOnPlacementsAdvice(t *testing.T) {
	holder, other := peerID(t), peerID(t)
	advice := advised{by: map[string][]placements.Candidate{proxy.Name: {
		{Peer: holder, Holds: true, Room: 0.9, Addresses: []string{"203.0.113.7"}, Port: 40001, Protocol: "postgres", Transport: "tcp"},
		{Peer: holder, Holds: true, Room: 0.9, Addresses: []string{"203.0.113.7"}, Port: 40002, Protocol: "https", Transport: "tcp"},
		{Peer: other, Room: 1, Addresses: []string{"203.0.113.8"}},
	}}}
	s, err := build(Config{NodeZone: "nodes.example.com"}, inCloud(serving("unused")))
	require.NoError(t, err)
	s.opts.advice = advice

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
	warm, cold := peerID(t), peerID(t)
	nodes := nodesOf([]placements.Candidate{
		{Peer: warm, Holds: true, Addresses: []string{"203.0.113.1"}},
		{Peer: cold, Addresses: []string{"203.0.113.2"}},
	}, "shop.example.com", false)
	require.Equal(t, []string{warm.String(), cold.String()}, []string{nodes[0].Peer, nodes[1].Peer})
	require.Empty(t, nodes[0].Sockets, "a certificate is not a socket")

	view := serving("gateway", node{Peer: "discovered", Addresses: []string{"203.0.113.9"}})
	s, err := build(Config{}, withPeers(view))
	require.NoError(t, err)
	require.Empty(t, s.gateways(t.Context(), "shop.example.com", "gateway"), "with no placement to ask")
	s.opts.advice = advised{err: errors.New("placement is out")}
	require.Empty(t, s.gateways(t.Context(), "shop.example.com", "gateway"), "discovery answered for placement")
	require.Empty(t, s.served(t.Context(), "shop.example.com"))

	s.opts.advice = advised{by: map[string][]placements.Candidate{"gateway": {{Peer: warm, Holds: true}}}}
	require.Equal(t, warm.String(), s.gateways(t.Context(), "shop.example.com", "gateway")[0].Peer)
}

// heldNothing is a worker beside dns holding deployments it cannot read.
type heldNothing struct{ held []string }

func (h heldNothing) Placements() []string { return h.held }
func (heldNothing) At(context.Context, manifests.Deployment) (*specs.Project, manifests.Pointer, error) {
	return nil, manifests.Pointer{}, errors.New("not readable here")
}
func (heldNothing) Guests() zone.Guests { return nil }
func (heldNothing) Resolve(context.Context, engine.Target) (invoke.Spec, error) {
	return invoke.Spec{}, errors.New("nothing to resolve")
}

// dns tells placement the zones it holds, the cloud's own always, and the queries
// it is answering; a deployment whose project it cannot read holds no zone.
func TestDnsReportsTheZonesItHolds(t *testing.T) {
	s, err := build(Config{}, inCloud(serving("x")))
	require.NoError(t, err)
	s.handling.Add(4)
	n := servicetest.As(servicetest.New(t, peertest.Net(t)), Name)
	got := reporting{s: s, h: n, cloud: []string{"tau.example.com", "", "example.com"}, beside: heldNothing{held: []string{"shop/prod", "not-a-deployment"}}}.Report()
	require.Equal(t, 1.0, got.Room)
	require.Equal(t, uint64(4), got.Handling)
	require.Equal(t, []placements.Placement{{Resource: "example.com"}, {Resource: "tau.example.com"}}, got.Placements)
	require.Len(t, reporting{s: s, h: n}.Report().Placements, 0)
}
