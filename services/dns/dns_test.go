package dns

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/miekg/dns"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
	worker "github.com/taubyte/tau/services/worker/client"
)

// cloud is what dns answers from in a test, as one table of nodes by name: the
// proxies placement says carry a name, or the nodes of a service it advises for any
// name, the service named by a key with no dot. A lan puts it on the network.
type cloud struct {
	nodes map[string][]node
	err   error

	// srv is the proxies placement says hold each SRV id.
	srv map[string][]node

	// placement is what answers it once it is on the network.
	placement *placementtest.Placement
}

// asked is the last name placement was asked about.
func (c *cloud) asked() string {
	asked := c.placement.Asked()
	if len(asked) == 0 {
		return ""
	}
	return asked[len(asked)-1]
}

// candidates is rows as placement answers them for name: one per socket the row
// holds for that name, or one with no socket when it holds none; placement keys
// what it holds by name, so another name's socket is never in the answer.
func candidates(t testing.TB, rows []node, name string) []placements.Candidate {
	var out []placements.Candidate
	for _, n := range rows {
		c := placements.Candidate{Peer: peerOfRow(t, n.Peer), Holds: true, Room: 1 - n.Load, Addresses: n.Addresses}
		held := false
		for _, sock := range n.Sockets {
			if !strings.EqualFold(sock.Host, name) {
				continue
			}
			held = true
			c.Port = int(sock.Port)
			out = append(out, c)
		}
		if !held {
			out = append(out, c)
		}
	}
	return out
}

// advice is rows as placement's advice for name, every row a carrier.
func advice(t testing.TB, rows []node, name string) placements.Advice {
	return placements.Advice{Candidates: candidates(t, rows, name), Carriers: len(rows)}
}

// peerOfRow is a row's peer as placement names it: the id it spells, or one minted
// from the word.
func peerOfRow(t testing.TB, id string) peer.ID {
	if p, err := peer.Decode(id); err == nil {
		return p
	}
	p, err := peer.Decode(peerNamed(t, id))
	require.NoError(t, err)
	return p
}

// named is rows with each unnamed one given a name of its own, so each is a node.
func named(key string, rows []node) []node {
	out := slices.Clone(rows)
	for i := range out {
		if out[i].Peer == "" {
			out[i].Peer = fmt.Sprintf("%s#%d", key, i)
		}
	}
	return out
}

// lan is a test's network: each instance on it connected to those before it, and the
// cloud-wide cm block every section on a node carries.
type lan struct {
	mn    *taupeer.Mocknet
	nodes []*servicetest.Instance
	cm    cm.Config

	// resolvers are the workers on it answering a zone's resolver.
	resolvers []*asked

	// faulted is when the network last made a fault between its nodes, as far as
	// it was looked at; count is how many it had made then.
	mu      sync.Mutex
	count   uint64
	faulted time.Time
}

// heal is how far past the moment it was made a fault reaches. A cut lasts up to a
// second and is counted once, as it begins; the nodes it took apart are held back by
// discovery until they connect again, and the sessions it reset are read through
// once more after it. A query made in that time can fail with no fault of its own.
const heal = 3 * time.Second

// lastFault is when the network last made a fault between l's nodes: now, if it
// made one since the last look.
func (l *lan) lastFault() time.Time {
	count := l.faults()
	l.mu.Lock()
	defer l.mu.Unlock()
	if count != l.count {
		l.count, l.faulted = count, time.Now()
	}
	return l.faulted
}

func newLAN(t testing.TB) *lan { return &lan{mn: peertest.Net(t)} }

// faults is how many faults the network has made between any two of l's nodes so
// far. It only grows.
func (l *lan) faults() uint64 {
	var n uint64
	for i, a := range l.nodes {
		for _, b := range l.nodes[i+1:] {
			n += l.mn.Faulted(a.ID(), b.ID())
		}
	}
	return n
}

// errAskAgain is a SERVFAIL the network made, which a resolver asks again.
var errAskAgain = errors.New("the network failed the query, and it is asked again")

// answered is what ask answers, as a resolver has it: asked again while it answers
// SERVFAIL, dns's "not now", and the network made a fault between two of l's nodes
// as it answered or within heal before. Before it asks again, what the resolvers on
// l were asked by the query the network failed is let go, once none of it was asked
// twice. A SERVFAIL with no fault beside it is dns's answer, and so is any other.
func (l *lan) answered(t testing.TB, ask func() *dns.Msg) *dns.Msg {
	t.Helper()
	marks := make([]int, len(l.resolvers))
	for i, r := range l.resolvers {
		marks[i] = r.mark()
	}
	var reply *dns.Msg
	rpc.Retry{}.Do(t.Context(), func() error {
		for i, r := range l.resolvers {
			r.rewind(t, marks[i])
		}
		start := time.Now()
		last := l.lastFault()
		reply = ask()
		if reply.Rcode == dns.RcodeServerFailure && (l.lastFault() != last || start.Sub(last) < heal) {
			return errAskAgain
		}
		return nil
	})
	return reply
}

// server is dns as a test reaches it: the service, and the network it answers from.
type server struct {
	*Service
	l *lan
}

// ask is the server's answer to q, as a resolver has it (lan.answered).
func (s server) ask(t testing.TB, q *dns.Msg) *dns.Msg {
	t.Helper()
	return s.l.answered(t, func() *dns.Msg { return s.Answer(q) })
}

// instance is a new instance on l.
func (l *lan) instance(t testing.TB) *servicetest.Instance {
	t.Helper()
	in := servicetest.New(t, l.mn, l.nodes...)
	l.nodes = append(l.nodes, in)
	return in
}

// dns is dns started on an instance of its own beside placement answering c, its
// section cfg, the instance knowing each node's addresses as identify records what a
// node announces, with what runs beside it: a worker holding projects, or a part
// every service on a node shares.
func (l *lan) dns(t testing.TB, c *cloud, cfg hostConfig, beside ...any) (server, *servicetest.Instance) {
	t.Helper()
	c.placement = placementtest.Serve(t, l.instance(t))
	in := l.instance(t)
	for key, rows := range c.nodes {
		rows = named(key, rows)
		if strings.Contains(key, ".") {
			c.placement.Set(service.Proxy, key, advice(t, rows, key))
		} else {
			c.placement.SetEvery(key, advice(t, rows, ""))
		}
		for _, n := range rows {
			announced(in, peerOfRow(t, n.Peer), n.Addresses...)
		}
	}
	for id, rows := range c.srv {
		rows = named(id, rows)
		c.placement.Set(service.Proxy, id, advice(t, rows, id))
		for _, n := range rows {
			announced(in, peerOfRow(t, n.Peer), n.Addresses...)
		}
	}
	if c.err != nil {
		c.placement.Fail(c.err)
	}
	return l.started(t, in, cfg, beside...), in
}

// started is dns started on in, once in finds everything on l.
func (l *lan) started(t testing.TB, in *servicetest.Instance, cfg hostConfig, beside ...any) server {
	t.Helper()
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:0"
	}
	in.Configure(Name, l.section(cfg))
	for _, b := range beside {
		in.Carry(b)
	}
	for _, id := range []protocol.ID{placements.Protocol, manifests.Protocol, worker.Protocol} {
		if slices.ContainsFunc(l.nodes, func(n *servicetest.Instance) bool { return n != in && slices.Contains(n.Host().Mux().Protocols(), id) }) {
			require.Eventually(t, func() bool { return len(discovery.Find(in, id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond, "discovery never found %s", id)
		}
	}
	s, err := New(in.For(t, Name))
	require.NoError(t, err)
	in.Start(t, Name, s)
	return server{Service: s, l: l}
}

// section is dns's section as a node decodes it: the cloud-wide cm block first, as
// cm's helpers on the node read it, then dns's own.
func (l *lan) section(cfg hostConfig) func(any) error {
	return func(into any) error {
		if err := roundTrip(cloudWide{CM: l.cm}, into); err != nil {
			return err
		}
		return roundTrip(cfg, into)
	}
}

// announced is addresses in's peerstore holds for p, as identify records them.
func announced(in *servicetest.Instance, p peer.ID, addresses ...string) {
	var addrs []ma.Multiaddr
	for _, a := range addresses {
		ip, err := netip.ParseAddr(a)
		if err != nil || ip.Zone() != "" {
			continue
		}
		proto := "ip6"
		if ip.Is4() {
			proto = "ip4"
		}
		addr, err := ma.NewMultiaddr("/" + proto + "/" + ip.String() + "/tcp/4001")
		if err != nil {
			continue
		}
		addrs = append(addrs, addr)
	}
	in.Host().Peerstore().AddAddrs(p, addrs, peerstore.PermanentAddrTTL)
}

func serving(name string, nodes ...node) *cloud {
	return &cloud{nodes: map[string][]node{name: nodes}}
}

// newService is dns over c answering for example.com, a zone pointing
// shop.example.com at its project's proxy, its section adjusted.
func newService(t testing.TB, c *cloud, adjust func(*Config)) server {
	t.Helper()
	var cfg hostConfig
	if adjust != nil {
		adjust(&cfg.Config)
	}
	z := zoneOf("example.com", "").pointing("shop")
	return publishedZone(t, c, cfg, z.hosts(), compiledWith(t, z), nil)
}

func query(name string, qtype uint16) *dns.Msg {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), qtype)
	return m
}

// TestAnAnswerIsAStatsReadTurnedIntoRecords, in the order discovery gave it —
// least loaded first, because many clients take the first address.
func TestAnAnswerIsPlacementsAdviceTurnedIntoRecords(t *testing.T) {
	r := serving("shop.example.com",
		node{Peer: "idle", Load: 0.1, Addresses: []string{"203.0.113.1"}},
		node{Peer: "busy", Load: 0.9, Addresses: []string{"203.0.113.2"}},
	)
	s := newService(t, r, nil)

	reply := s.ask(t, query("shop.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.True(t, reply.Authoritative)
	require.Len(t, reply.Answer, 2)

	require.Equal(t, "203.0.113.1", reply.Answer[0].(*dns.A).A.String(),
		"the node placement names first is first, and first is what most clients use")
	require.Equal(t, "203.0.113.2", reply.Answer[1].(*dns.A).A.String())
	require.Equal(t, uint32(30), reply.Answer[0].Header().Ttl)

	require.Equal(t, "shop.example.com", r.asked(),
		"the trailing dot is not part of the name placement knows")
}

// TestNothingServingIsServfailAndNeverNxdomain. A name whose nodes are all
// restarting exists and is momentarily unserved; NXDOMAIN is cached negatively
// by every resolver in the path and turns a ten-second gap into minutes.
func TestNothingServingIsServfailAndNeverNxdomain(t *testing.T) {
	s := newService(t, &cloud{}, nil)

	reply := s.ask(t, query("shop.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeServerFailure, reply.Rcode)
	require.NotEqual(t, dns.RcodeNameError, reply.Rcode)
	require.Empty(t, reply.Answer)
}

// TestATypeWeDoNotServeIsNoerrorAndNeverNxdomain. The name exists; this server
// has no MX for it. NXDOMAIN would tell the resolver the NAME is absent, which
// it may then apply to every other type.
func TestATypeWeDoNotServeIsNoerrorAndNeverNxdomain(t *testing.T) {
	s := newService(t, serving("shop.example.com",
		node{Addresses: []string{"203.0.113.1"}}), nil)

	for _, qtype := range []uint16{dns.TypeMX, dns.TypeTXT, dns.TypeSRV, dns.TypeCNAME} {
		reply := s.ask(t, query("shop.example.com", qtype))
		require.Equal(t, dns.RcodeSuccess, reply.Rcode, dns.TypeToString[qtype])
		require.Empty(t, reply.Answer, dns.TypeToString[qtype])
	}
}

// TestAAndAaaaAreAnsweredFromTheSameReport, each taking only the addresses it
// can actually carry.
func TestAAndAaaaAreAnsweredFromTheSameReport(t *testing.T) {
	s := newService(t, serving("shop.example.com", node{
		Addresses: []string{"203.0.113.1", "2001:db8::1"},
	}), nil)

	v4 := s.ask(t, query("shop.example.com", dns.TypeA))
	require.Len(t, v4.Answer, 1)
	require.Equal(t, "203.0.113.1", v4.Answer[0].(*dns.A).A.String())

	v6 := s.ask(t, query("shop.example.com", dns.TypeAAAA))
	require.Len(t, v6.Answer, 1)
	require.Equal(t, "2001:db8::1", v6.Answer[0].(*dns.AAAA).AAAA.String())
}

// TestAnAddressThatIsNotAnIpIsSkipped. discovery carries what nodes report and
// parses nothing, so a hostname is a legitimate entry and simply cannot be an
// A record.
func TestAnAddressThatIsNotAnIpIsSkipped(t *testing.T) {
	s := newService(t, serving("shop.example.com",
		node{Peer: "a", Addresses: []string{"edge.example.com", "not an ip at all"}},
		node{Peer: "b", Addresses: []string{"203.0.113.9"}},
	), nil)

	reply := s.ask(t, query("shop.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1, "the node with no usable address is simply not in the answer")
	require.Equal(t, "203.0.113.9", reply.Answer[0].(*dns.A).A.String())
}

// TestAnAnswerIsCappedSoItFitsADatagram. Truncation sends every resolver back
// over TCP, which is a cost paid on every query to punish a name for being
// popular.
func TestAnAnswerIsCappedSoItFitsADatagram(t *testing.T) {
	var nodes []node
	for i := range 40 {
		nodes = append(nodes, node{
			Peer:      string(rune('a' + i%26)),
			Addresses: []string{net.IPv4(203, 0, 113, byte(i+1)).String()},
		})
	}
	s := newService(t, serving("shop.example.com", nodes...), func(c *Config) { c.MaxRecords = 4 })

	reply := s.ask(t, query("shop.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 4)
	require.Equal(t, "203.0.113.1", reply.Answer[0].(*dns.A).A.String(),
		"and the cap keeps the FRONT of the list, which is the least loaded end")
}

// TestOneNodeWithManyAddressesStillRespectsTheCap — the inner loop has to break
// out too, not just the outer one.
func TestOneNodeWithManyAddressesStillRespectsTheCap(t *testing.T) {
	var addrs []string
	for i := range 20 {
		addrs = append(addrs, net.IPv4(203, 0, 113, byte(i+1)).String())
	}
	s := newService(t, serving("shop.example.com", node{Addresses: addrs}),
		func(c *Config) { c.MaxRecords = 3 })

	require.Len(t, s.ask(t, query("shop.example.com", dns.TypeA)).Answer, 3)
}

// TestTheNameIsNormalisedBeforeItIsLookedUp. DNS is case-insensitive on the
// wire and discovery keys are exact, so a query in mixed case must not miss.
func TestTheNameIsNormalisedBeforeItIsLookedUp(t *testing.T) {
	r := serving("shop.example.com", node{Addresses: []string{"203.0.113.1"}})
	s := newService(t, r, nil)

	reply := s.ask(t, query("SHOP.Example.COM", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
	name := r.asked()
	require.Equal(t, "shop.example.com", name)
	require.Equal(t, "SHOP.Example.COM.", reply.Answer[0].Header().Name,
		"but the record echoes the name as asked, which is what a resolver matches on")
}

func TestAMalformedQuestionIsAFormatError(t *testing.T) {
	s := newService(t, serving("shop.example.com"), nil)

	none := new(dns.Msg)
	require.Equal(t, dns.RcodeFormatError, s.Answer(none).Rcode)

	two := new(dns.Msg)
	two.SetQuestion(dns.Fqdn("a.example.com"), dns.TypeA)
	two.Question = append(two.Question, dns.Question{
		Name: dns.Fqdn("b.example.com"), Qtype: dns.TypeA, Qclass: dns.ClassINET,
	})
	require.Equal(t, dns.RcodeFormatError, s.Answer(two).Rcode,
		"answering the first and ignoring the second is a reply that does not match the request")

	root := new(dns.Msg)
	root.SetQuestion(".", dns.TypeA)
	require.Equal(t, dns.RcodeFormatError, s.Answer(root).Rcode)
}

func TestANonInternetClassIsNotImplemented(t *testing.T) {
	s := newService(t, serving("shop.example.com"), nil)
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn("shop.example.com"), dns.TypeA)
	m.Question[0].Qclass = dns.ClassCHAOS
	require.Equal(t, dns.RcodeNotImplemented, s.Answer(m).Rcode)
}

func TestASectionThatSaysNothingIsDefaulted(t *testing.T) {
	s := newService(t, serving("x"), nil)
	require.Equal(t, DefaultTTL, s.cfg.TTL)
	require.Equal(t, DefaultMaxRecords, s.cfg.MaxRecords)
}

func TestTheConfiguredTtlReachesTheRecord(t *testing.T) {
	s := newService(t, serving("shop.example.com",
		node{Addresses: []string{"203.0.113.1"}}),
		func(c *Config) { c.TTL = 5 * time.Second })

	reply := s.ask(t, query("shop.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, uint32(5), reply.Answer[0].Header().Ttl)
}

// TestItAnswersOverTheWireOnBothTransports. UDP and TCP both, because a
// truncated UDP answer sends every resolver back over TCP — a server listening
// on one fails exactly the largest answers.
func TestItAnswersOverTheWireOnBothTransports(t *testing.T) {
	s := newService(t, serving("shop.example.com",
		node{Addresses: []string{"203.0.113.1"}}), nil)

	addrs := s.Addrs()
	require.Len(t, addrs, 2, "one packet conn and one listener, on the section's address")

	for _, addr := range addrs {
		proto := addr.Network()
		c := &dns.Client{Net: proto, Timeout: 5 * time.Second}
		reply := s.l.answered(t, func() *dns.Msg {
			reply, _, err := c.Exchange(query("shop.example.com", dns.TypeA), addr.String())
			require.NoError(t, err, proto)
			return reply
		})
		require.Equal(t, dns.RcodeSuccess, reply.Rcode, proto)
		require.Len(t, reply.Answer, 1, proto)
		require.Equal(t, "203.0.113.1", reply.Answer[0].(*dns.A).A.String(), proto)
	}
}

func TestListenTwiceIsRefusedAndCloseIsIdempotent(t *testing.T) {
	s := newService(t, serving("shop.example.com"), nil)

	require.Error(t, s.Listen("127.0.0.1:0"), "Start listened already")

	require.NoError(t, s.Close())
	require.NoError(t, s.Close())
	require.Error(t, s.Listen("127.0.0.1:0"), "a closed server does not come back")
	require.Empty(t, s.Addrs())
}

func TestListenReportsAFailureToBind(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	in.Configure(Name, func(into any) error { return roundTrip(hostConfig{Config: Config{Listen: "256.256.256.256:53"}}, into) })
	s, err := New(in.For(t, Name))
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.Error(t, s.Start(t.Context()))
}

// A workload's own port never leaves its node: the container engine allocates a
// host port and a proxy on that node forwards to it over p2p. Nobody authors
// the port a client dials either — the kernel gives it to whichever listener
// asked — so SRV is the only way a client ever learns it, and an A record
// structurally cannot carry it. A proxy's SRV records are at its SRV name.

// srvID is the SRV id cm gave a proxy, and srvName its name under the services zone.
const (
	srvID   = "s7v2k4qa"
	srvName = srvID + ".srv.tau.servicetest"
)

// on is the socket a node holds for an SRV id, at port.
func on(id string, port uint16) []socket {
	return []socket{{Host: id, Port: port}}
}

// srvService is dns beside the cloud's services, the proxies placement says hold the
// SRV id srvID being nodes.
func srvService(t *testing.T, cfg hostConfig, nodes ...node) (server, *cloud) {
	t.Helper()
	c := &cloud{srv: map[string][]node{srvID: nodes}}
	s, _ := newLAN(t).dns(t, c, cfg, catalog)
	return s, c
}

func TestSrvCarriesEachHoldersPortAndPointsAtTheSrvName(t *testing.T) {
	s, _ := srvService(t, hostConfig{},
		node{Peer: peerNamed(t, "idle"), Load: 0.1, Sockets: on(srvID, 8443), Addresses: []string{"203.0.113.1"}},
		node{Peer: peerNamed(t, "busy"), Load: 0.9, Sockets: on(srvID, 41337), Addresses: []string{"203.0.113.2"}},
	)

	reply := s.ask(t, query(srvName, dns.TypeSRV))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 2)

	first := reply.Answer[0].(*dns.SRV)
	require.Equal(t, uint16(8443), first.Port, "the port an A record cannot carry")
	require.Equal(t, srvName+".", first.Target, "the SRV name, whose addresses are the holders'")
	require.Equal(t, uint16(0), first.Priority, "one priority, so weight is what decides")

	second := reply.Answer[1].(*dns.SRV)
	require.Equal(t, uint16(41337), second.Port, "each holder at the port its kernel gave it")
	require.Greater(t, first.Weight, second.Weight,
		"the idle node gets the larger share — the load ordering survives into the answer")
}

func TestTheSrvNameAnswersItsHoldersAddresses(t *testing.T) {
	s, _ := srvService(t, hostConfig{},
		node{Peer: peerNamed(t, "one"), Sockets: on(srvID, 9000), Addresses: []string{"203.0.113.7", "2001:db8::1"}},
		node{Peer: peerNamed(t, "two"), Sockets: on(srvID, 9001), Addresses: []string{"203.0.113.8"}},
	)

	var v4 []string
	for _, rr := range s.ask(t, query(srvName, dns.TypeA)).Answer {
		v4 = append(v4, rr.(*dns.A).A.String())
	}
	require.ElementsMatch(t, []string{"203.0.113.7", "203.0.113.8"}, v4)
	aaaa := s.ask(t, query(srvName, dns.TypeAAAA)).Answer
	require.Len(t, aaaa, 1)
	require.Equal(t, "2001:db8::1", aaaa[0].(*dns.AAAA).AAAA.String())

	mx := s.ask(t, query(srvName, dns.TypeMX))
	require.Equal(t, dns.RcodeSuccess, mx.Rcode, "the name exists and holds no MX")
	require.Empty(t, mx.Answer)
}

// The label SRV names sit under is an empty non-terminal: a resolver minimising what
// it asks asks it first, and NXDOMAIN there would hide every SRV name below it.
func TestTheSrvLabelExistsAndNothingIsNamedBelowAnSrvName(t *testing.T) {
	s, _ := srvService(t, hostConfig{},
		node{Peer: peerNamed(t, "p"), Sockets: on(srvID, 9000), Addresses: []string{"203.0.113.1"}})

	for _, qtype := range []uint16{dns.TypeA, dns.TypeNS, dns.TypeSRV} {
		reply := s.ask(t, query("srv.tau.servicetest", qtype))
		require.Equal(t, dns.RcodeSuccess, reply.Rcode)
		require.Empty(t, reply.Answer)
	}
	require.Equal(t, dns.RcodeNameError, s.ask(t, query("_https._tcp."+srvName, dns.TypeSRV)).Rcode)
}

// TestTheSrvTargetsAddressesRideAlong, so a client does not pay a second round
// trip for something this server already had in hand.
func TestTheSrvTargetsAddressesRideAlong(t *testing.T) {
	s, _ := srvService(t, hostConfig{},
		node{Peer: peerNamed(t, "one"), Sockets: on(srvID, 9000), Addresses: []string{"203.0.113.7", "2001:db8::1"}})

	reply := s.ask(t, query(srvName, dns.TypeSRV))
	require.Len(t, reply.Answer, 1)
	require.Len(t, reply.Extra, 2, "one A and one AAAA for the target")

	var names []string
	for _, rr := range reply.Extra {
		names = append(names, rr.Header().Name)
	}
	require.Equal(t, []string{srvName + ".", srvName + "."}, names)
}

// A node still warming up reports no socket for the id; routing to it would be
// routing to a refusal.
func TestANodeWithNoProxyPortIsNotAnSrvAnswer(t *testing.T) {
	s, _ := srvService(t, hostConfig{},
		node{Peer: peerNamed(t, "up"), Sockets: on(srvID, 8443), Addresses: []string{"203.0.113.1"}},
		node{Peer: peerNamed(t, "warming"), Addresses: []string{"203.0.113.2"}},
	)

	reply := s.ask(t, query(srvName, dns.TypeSRV))
	require.Len(t, reply.Answer, 1)
	require.Len(t, reply.Extra, 1)
	require.Equal(t, "203.0.113.1", reply.Extra[0].(*dns.A).A.String(), "only the node with a listener for it")
}

func TestSrvWithNothingServingIsServfail(t *testing.T) {
	s, _ := srvService(t, hostConfig{})
	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query(srvName, dns.TypeSRV)).Rcode)
	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query(srvName, dns.TypeA)).Rcode, "unserved is not absent")

	// And when every holder lacks a port, which is the same outcome for a different
	// reason.
	s2, _ := srvService(t, hostConfig{}, node{Peer: peerNamed(t, "p"), Addresses: []string{"203.0.113.1"}})
	require.Equal(t, dns.RcodeServerFailure, s2.ask(t, query(srvName, dns.TypeSRV)).Rcode)
}

func TestTheSrvIDIsWhatPlacementIsAskedAbout(t *testing.T) {
	s, c := srvService(t, hostConfig{},
		node{Peer: peerNamed(t, "p"), Sockets: on(srvID, 8443), Addresses: []string{"203.0.113.1"}})

	s.ask(t, query(strings.ToUpper(srvName), dns.TypeSRV))
	require.Equal(t, srvID, c.asked())
}

func TestAnSrvAnswerIsCapped(t *testing.T) {
	var nodes []node
	for i := range 20 {
		nodes = append(nodes, node{
			Peer: peerNamed(t, fmt.Sprintf("peer%02d", i)), Sockets: on(srvID, 8443),
			Addresses: []string{net.IPv4(203, 0, 113, byte(i+1)).String()},
		})
	}
	s, _ := srvService(t, hostConfig{Config: Config{MaxRecords: 3}}, nodes...)

	require.Len(t, s.ask(t, query(srvName, dns.TypeSRV)).Answer, 3)
}

// An SRV question anywhere else is a zone's: no proxy is ever looked up by the name
// a client asks under.
func TestAnSrvQuestionElsewhereIsNeverAProxysPort(t *testing.T) {
	s := newService(t, serving("shop.example.com",
		node{Peer: peerNamed(t, "p"), Sockets: []socket{{Host: "shop.example.com", Port: 8443}}, Addresses: []string{"203.0.113.1"}}), nil)

	reply := s.ask(t, query("shop.example.com", dns.TypeSRV))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer, "the name is served and holds no SRV record")
	require.Equal(t, dns.RcodeNameError, s.ask(t, query("_https._tcp.shop.example.com", dns.TypeSRV)).Rcode,
		"a name its zone does not declare")
}

func TestWeightNeverReachesZero(t *testing.T) {
	// RFC 2782 treats weight 0 as "use only if nothing else is available", and
	// this server already filters out nodes it does not want traffic on.
	require.Equal(t, uint16(1), weightOf(1.0))
	require.Equal(t, uint16(1), weightOf(0.999))
	require.Equal(t, uint16(100), weightOf(0))
	require.Greater(t, weightOf(0.1), weightOf(0.9))
}

// A node runs proxies for every project it holds, so a socket for another id is
// never an answer: one proxy's port is not another's.
func TestASocketForAnotherIDIsNotAnAnswer(t *testing.T) {
	s, _ := srvService(t, hostConfig{},
		node{Peer: peerNamed(t, "mixed"), Addresses: []string{"203.0.113.9"}, Sockets: on("q4m7x2ka", 41337)})

	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query(srvName, dns.TypeSRV)).Rcode)
}

// peerNamed mints a REAL peer id, deterministically, from a readable name, as
// placement names a node.
//
// The seed is the name, so a case reads as `peerNamed(t, "idle")` and still
// carries an id with the shape and the length of a real one.
func peerNamed(t testing.TB, name string) string {
	t.Helper()

	seed := sha256.Sum256([]byte(name))
	priv, _, err := crypto.GenerateEd25519Key(bytes.NewReader(seed[:]))
	require.NoError(t, err)

	id, err := peer.IDFromPrivateKey(priv)
	require.NoError(t, err)
	return id.String()
}

// TestAMappedAddressIsAnARecordAndAZonedOneIsNone: an IPv4 address written in its
// IPv6 form answers A, as net.ParseIP's To4 did, and a link-local address with a
// zone answers nothing anywhere else.
func TestAMappedAddressIsAnARecordAndAZonedOneIsNone(t *testing.T) {
	s := newService(t, serving("shop.example.com",
		node{Peer: "a", Addresses: []string{"::ffff:203.0.113.7", "fe80::1%eth0", "2001:db8::5"}},
	), nil)

	a := s.ask(t, query("shop.example.com", dns.TypeA)).Answer
	require.Len(t, a, 1)
	require.Equal(t, "203.0.113.7", a[0].(*dns.A).A.String())

	aaaa := s.ask(t, query("shop.example.com", dns.TypeAAAA)).Answer
	require.Len(t, aaaa, 1, "the zoned address is not an answer")
	require.Equal(t, "2001:db8::5", aaaa[0].(*dns.AAAA).AAAA.String())
}

// TestManyAddressesUnderALargeCapAreEachTheirOwn: past the addresses held on the
// stack, and every record keeps its own address.
func TestManyAddressesUnderALargeCapAreEachTheirOwn(t *testing.T) {
	var addrs []string
	for i := range 50 {
		addrs = append(addrs, net.IPv4(203, 0, 113, byte(i+1)).String(), fmt.Sprintf("2001:db8::%x", i+1))
	}
	s := newService(t, serving("shop.example.com", node{Addresses: addrs}),
		func(c *Config) { c.MaxRecords = 64 })

	a := s.ask(t, query("shop.example.com", dns.TypeA)).Answer
	require.Len(t, a, 50)
	aaaa := s.ask(t, query("shop.example.com", dns.TypeAAAA)).Answer
	require.Len(t, aaaa, 50)
	for i := range 50 {
		require.Equal(t, net.IPv4(203, 0, 113, byte(i+1)).String(), a[i].(*dns.A).A.String())
		require.Equal(t, fmt.Sprintf("2001:db8::%x", i+1), aaaa[i].(*dns.AAAA).AAAA.String())
	}
}

func TestAnAnswersRecordsAreThreeAllocations(t *testing.T) {
	var nodes []node
	for i := range 8 {
		nodes = append(nodes, node{Addresses: []string{net.IPv4(203, 0, 113, byte(i+1)).String(), fmt.Sprintf("2001:db8::%x", i+1)}})
	}
	// Only the records are measured: a running service's own loops allocate beside them.
	cfg, err := Config{}.withDefaults()
	require.NoError(t, err)
	s := &Service{cfg: cfg}
	require.LessOrEqual(t, testing.AllocsPerRun(100, func() { s.records(nodes, "shop.example.com.", false) }), 3.0,
		"the record list, the records and their addresses")
	require.LessOrEqual(t, testing.AllocsPerRun(100, func() { s.records(nodes, "shop.example.com.", true) }), 3.0)
}
