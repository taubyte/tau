package dns

import (
	"context"
	"errors"
	"testing"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/stats"
	placements "github.com/taubyte/tau/services/placement"
	"github.com/taubyte/tau/services/proxy"
)

// advised is placement answering per service, or failing.
type advised struct {
	by  map[string][]placements.Candidate
	err error
}

func (a advised) Advise(_ context.Context, service, _ string) ([]placements.Candidate, error) {
	return a.by[service], a.err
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
	s, err := build(Config{NodeZone: "nodes.example.com"}, withRouter(serving("unused")), withAdvice(advice))
	require.NoError(t, err)

	reply := s.Answer(query("db.shop.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1, "a proxy not holding the name was answered")
	require.Equal(t, "203.0.113.7", reply.Answer[0].(*dns.A).A.String())

	reply = s.Answer(query("_postgres._tcp.db.shop.example.com", dns.TypeSRV))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, uint16(40001), reply.Answer[0].(*dns.SRV).Port)

	_, err = build(Config{}, withRouter(serving("x")), withAdvice(nil))
	require.Error(t, err)
}

// A generated name nobody holds a socket for is answered by the gateways, those
// holding its certificate first; placement out, the stats view answers.
func TestAGeneratedNameIsAnsweredByItsGatewaysFirst(t *testing.T) {
	warm, cold := peerID(t), peerID(t)
	nodes := nodesOf([]placements.Candidate{
		{Peer: warm, Holds: true, Addresses: []string{"203.0.113.1"}},
		{Peer: cold, Addresses: []string{"203.0.113.2"}},
	}, "shop.example.com", false)
	require.Equal(t, []string{warm.String(), cold.String()}, []string{nodes[0].Peer, nodes[1].Peer})
	require.Empty(t, nodes[0].Sockets, "a certificate is not a socket")

	fallback := serving("gateway", stats.Node{Peer: "stats", Ready: true, Addresses: []string{"203.0.113.9"}})
	s, err := build(Config{}, withRouter(fallback), withAdvice(advised{err: errors.New("placement is out")}))
	require.NoError(t, err)
	require.Equal(t, "stats", s.gateways(t.Context(), "shop.example.com", "gateway")[0].Peer)
	require.Empty(t, s.served(t.Context(), "shop.example.com"), "the stats view holds no socket for it")

	s, err = build(Config{}, withRouter(fallback), withAdvice(advised{by: map[string][]placements.Candidate{"gateway": {{Peer: warm, Holds: true}}}}))
	require.NoError(t, err)
	require.Equal(t, warm.String(), s.gateways(t.Context(), "shop.example.com", "gateway")[0].Peer)
}
