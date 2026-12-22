// Package dns answers queries, and does nothing else.
//
// It is one half of v1's seer; placement is the other. v1's seer answered DNS AND
// accumulated where everything is, and the two have different shapes: this half
// is read-mostly and latency-bound, the other is write-heavy and
// staleness-tolerant. Splitting them lets each be sized, deployed and reasoned
// about on its own, and it is why this package has no swarm identity, no
// gossip, and one dependency — a read.
//
// # What it answers
//
//   - the cloud's services by name, `<service>.tau.<cloud>` (services.go);
//   - a proxy's SRV name, `<id>.srv.tau.<cloud>` (srv.go);
//   - the names the cloud generates for deployments (generated.go);
//   - DNS-01 challenges (challenges.go), and CAA for the operator's zones;
//   - the zones projects declare: their records, the names they point at gateways
//     and proxies, and their resolver (zones.go).
//
// Any other name is REFUSED: this server is authoritative for no zone holding it.
//
// # Unserved is not absent
//
// A name that exists and that nothing serves right now is SERVFAIL. Its nodes may
// all be restarting, and NXDOMAIN is cached negatively by every resolver between
// here and the client, turning a ten-second gap into minutes of hard failure.
// NXDOMAIN is only for a name the cloud's configuration says does not exist.
//
// A QUERY FOR A TYPE THIS SERVICE DOES NOT SERVE IS NOERROR WITH NO ANSWERS,
// never NXDOMAIN. The name exists; this server has no MX for it. Saying
// NXDOMAIN to an MX query would tell the resolver the name itself is absent,
// and a resolver is entitled to apply that to every other type.
//
// # SRV, and why routing needs it
//
// A workload's own port never leaves the node it runs on: the container engine
// allocates a host port and tells the container about it, and a PROXY on that
// node accepts the connection and forwards it over p2p. Nobody authors the port
// a client dials either — the kernel gives it to whichever listener asked for
// one, per proxy and per node — so an SRV lookup is the only way a client ever
// learns it, and an A record structurally cannot carry a port.
//
// SRV can — `priority weight port target` — and its weight field is where the
// load ordering survives into the answer instead of being flattened away. A proxy's
// SRV records are at its own name, `<id>.srv.tau.<cloud>`, the id cm gave it (see
// srv.go).
//
// An SRV target is a NAME and not an address (RFC 2782): it is the name asked
// about, whose addresses are the nodes placement says serve it, and they ride along
// in the ADDITIONAL section so a client does not pay a second round trip for
// something this server already knows.
//
// AN ADDRESS THAT IS NOT AN IP IS SKIPPED RATHER THAN GUESSED AT. discovery carries
// what nodes report and parses nothing (deliberately — see its doc). A hostname
// in that list is a legitimate thing for a node to report and a thing this
// service cannot put in an A record, so it is passed over, and a node whose
// addresses are ALL unusable is simply not part of the answer.
package dns

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/dns/zone"
)

// Service answers DNS queries from placement's advice and the zones projects declare.
type Service struct {
	h       service.Host
	section hostConfig
	cfg     Config
	from    parts

	// handling is how many queries it is answering now, for placement.
	handling atomic.Int64

	// owned is what Start opened for it, closed with it.
	owned []io.Closer

	mu      sync.Mutex
	servers []*dns.Server
	closed  bool
}

// New makes dns on its node from its section.
func New(h service.Host) (*Service, error) {
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	return &Service{h: h, section: cfg}, nil
}

// assemble defaults and validates cfg exactly once, and takes what dns answers from.
// It does not listen.
func (s *Service) assemble(cfg Config, p parts) error {
	c, err := cfg.withDefaults()
	if err != nil {
		return err
	}
	s.cfg, s.from = c, p
	return nil
}

// Answer builds the reply to one query. It is the whole of this service's
// behaviour, and it touches no socket, so every rule above is a unit test.
func (s *Service) Answer(req *dns.Msg) *dns.Msg {
	return s.AnswerContext(context.Background(), req)
}

// AnswerContext is Answer with a deadline on whatever it has to look up.
//
// THE CONTEXT BOUNDS EVERY LOOKUP a query makes: which project owns a name, what
// placement advises, what a zone's resolver says. A resolver gives up in seconds,
// so a query that outlives its client is work nobody will read.
func (s *Service) AnswerContext(ctx context.Context, req *dns.Msg) *dns.Msg {
	reply := new(dns.Msg)
	reply.SetReply(req)
	reply.Authoritative = true

	// A query with no question, or with more than one, is not something to
	// guess at. The protocol allows a count above one and no resolver in
	// practice sends it; answering the first and ignoring the rest would be a
	// reply that does not correspond to the request.
	if len(req.Question) != 1 {
		reply.Rcode = dns.RcodeFormatError
		return reply
	}

	q := req.Question[0]
	if q.Qclass != dns.ClassINET {
		reply.Rcode = dns.RcodeNotImplemented
		return reply
	}

	name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
	if name == "" {
		reply.Rcode = dns.RcodeFormatError
		return reply
	}

	// A PROXY'S SRV NAME, the cloud's own: its port and its holders. See srv.go.
	if below, ok := s.underSrv(name); ok {
		return s.answerSrv(ctx, reply, below, name, q)
	}

	// A DNS-01 CHALLENGE, before anything an author wrote: the cloud's zone
	// is the cloud's, and only a cm node proves names in it. See
	// challenges.go.
	if s.answerChallenge(ctx, reply, name, q) {
		return reply
	}

	// THE CLOUD'S OWN ZONES, where no project declares a zone: its services by
	// name, and the names it generates for deployments. See services.go and
	// generated.go.
	if s.inCloud(name) {
		if q.Qtype == dns.TypeCAA {
			if records := s.caa(name, q.Name); records != nil {
				reply.Answer = records
				return reply
			}
		}
		if s.answerService(ctx, reply, name, q) || s.answerGenerated(ctx, reply, name, q) {
			return reply
		}
		// The apex of one of them: it exists, and holds nothing this server writes.
		return reply
	}

	// A ZONE A PROJECT DECLARES. See zones.go.
	in, err := s.covering(ctx, name)
	if err != nil {
		// Which zone the name is in could not be learnt, which says nothing about it.
		reply.Rcode = dns.RcodeServerFailure
		return reply
	}
	if in != nil {
		return s.answerZone(ctx, reply, in, name, q)
	}

	if q.Qtype == dns.TypeCAA {
		if records := s.caa(name, q.Name); records != nil {
			reply.Answer = records
			return reply
		}
	}

	// ANY OTHER NAME IS NOT THIS SERVER'S to answer: it is authoritative for no zone
	// holding it.
	reply.Authoritative = false
	reply.Rcode = dns.RcodeRefused
	return reply
}

// inCloud reports whether name is in one of the cloud's own zones: the one its
// services are named under, or the one it generates names in.
func (s *Service) inCloud(name string) bool {
	for _, zone := range []string{s.servicesZone(), s.generatedZone()} {
		if zone != "" && (name == zone || strings.HasSuffix(name, "."+zone)) {
			return true
		}
	}
	return false
}

func (s *Service) servicesZone() string {
	if s.from.services == nil {
		return ""
	}
	return s.from.services.Zone
}

func (s *Service) generatedZone() string {
	if s.from.generated == nil {
		return ""
	}
	return s.from.generated.Zone
}

// covering is the hosted zone a project declares that name is in, nil when none is.
func (s *Service) covering(ctx context.Context, name string) (*zone.Covered, error) {
	if s.from.zones == nil {
		return nil, nil
	}
	return s.from.zones.Covering(ctx, name)
}

// records turns nodes into A or AAAA records, in the order placement advised them —
// least loaded first — capped at MaxRecords.
//
// THE ORDER IS THE ROUTING DECISION. Many clients take the first address, and
// resolvers that shuffle will at least be shuffling a set drawn from the least
// loaded nodes rather than from the whole fleet.
func (s *Service) records(nodes []node, qname string, wantV6 bool) []dns.RR {
	var held [32]netip.Addr
	addrs := held[:0]
collect:
	for _, n := range nodes {
		for _, a := range n.Addresses {
			ip, err := netip.ParseAddr(a)
			if err != nil || ip.Zone() != "" {
				continue // a hostname is a legitimate report and not an A record
			}
			ip = ip.Unmap()
			if ip.Is4() == wantV6 {
				continue
			}
			addrs = append(addrs, ip)
			if len(addrs) >= s.cfg.MaxRecords {
				break collect
			}
		}
	}
	if len(addrs) == 0 {
		return nil
	}

	// The records and their addresses are cut from one array each.
	out := make([]dns.RR, len(addrs))
	hdr := dns.RR_Header{Name: qname, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: s.ttlSeconds()}
	if wantV6 {
		hdr.Rrtype = dns.TypeAAAA
		rrs, ips := make([]dns.AAAA, len(addrs)), make([]byte, 0, net.IPv6len*len(addrs))
		for i, ip := range addrs {
			at, b := len(ips), ip.As16()
			ips = append(ips, b[:]...)
			rrs[i] = dns.AAAA{Hdr: hdr, AAAA: ips[at:len(ips):len(ips)]}
			out[i] = &rrs[i]
		}
		return out
	}
	rrs, ips := make([]dns.A, len(addrs)), make([]byte, 0, net.IPv4len*len(addrs))
	for i, ip := range addrs {
		at, b := len(ips), ip.As4()
		ips = append(ips, b[:]...)
		rrs[i] = dns.A{Hdr: hdr, A: ips[at:len(ips):len(ips)]}
		out[i] = &rrs[i]
	}
	return out
}

func (s *Service) ttlSeconds() uint32 { return uint32(s.cfg.TTL / time.Second) }

// ServeDNS makes the service a dns.Handler.
func (s *Service) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	s.handling.Add(1)
	defer s.handling.Add(-1)
	ctx, cancel := context.WithTimeout(context.Background(), lookupBudget)
	defer cancel()

	w.WriteMsg(s.AnswerContext(ctx, req))
}

// lookupBudget bounds what one query may spend finding which project owns a
// name. A resolver gives up in a few seconds; work past that is work nobody
// will read.
const lookupBudget = 2 * time.Second

// Listen serves on addr over both UDP and TCP.
//
// BOTH, ALWAYS, AND THAT IS NOT BELT AND BRACES. A UDP answer that does not fit
// is truncated, and every resolver's response to truncation is to retry the
// same query over TCP. A server listening only on UDP fails exactly the queries
// whose answers are largest, which for this service means the most popular
// names on the biggest fleets.
func (s *Service) Listen(addr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("dns: this server has been closed")
	}
	if len(s.servers) > 0 {
		return errors.New("dns: already listening")
	}

	started := make(chan error, 2)
	for _, net_ := range []string{"udp", "tcp"} {
		srv := &dns.Server{
			Addr:              addr,
			Net:               net_,
			Handler:           s,
			NotifyStartedFunc: func() { started <- nil },
		}
		s.servers = append(s.servers, srv)
		go func(srv *dns.Server) {
			if err := srv.ListenAndServe(); err != nil {
				started <- fmt.Errorf("dns: %s: %w", srv.Net, err)
			}
		}(srv)
	}

	var errs []error
	for range s.servers {
		if err := <-started; err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// Addrs is where the servers actually bound, which is how a caller that asked
// for :0 finds out. UDP first, then TCP.
func (s *Service) Addrs() []net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []net.Addr
	for _, srv := range s.servers {
		if srv.PacketConn != nil {
			out = append(out, srv.PacketConn.LocalAddr())
		}
		if srv.Listener != nil {
			out = append(out, srv.Listener.Addr())
		}
	}
	return out
}

// Close stops both servers and releases what Start opened. It is safe to call twice.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	var errs []error
	for _, srv := range s.servers {
		if err := srv.Shutdown(); err != nil {
			errs = append(errs, err)
		}
	}
	s.servers = nil
	for _, c := range s.owned {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// caa is the operator's CAA records for a name at or under one of its zones,
// or nil when the name is in none.
func (s *Service) caa(name, qname string) []dns.RR {
	var out []dns.RR
	for _, c := range s.cfg.CAA {
		if name != c.Zone && !strings.HasSuffix(name, "."+c.Zone) {
			continue
		}
		out = append(out, &dns.CAA{
			Hdr:   dns.RR_Header{Name: qname, Rrtype: dns.TypeCAA, Class: dns.ClassINET, Ttl: uint32(s.cfg.TTL / time.Second)},
			Tag:   "issue",
			Value: c.Issuer,
		})
	}
	return out
}
