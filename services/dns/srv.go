package dns

import (
	"context"
	"strings"

	"github.com/miekg/dns"
)

// A proxy's port is answered at its SRV name, `<id>.srv.tau.<cloud>`: <id> is the
// SRV id cm gave the proxy when its deployment was deployed. The SRV records are
// one per node placement says holds the proxy's socket, at the port that node's
// kernel gave it, each targeting the SRV name itself, whose addresses are those
// nodes'. Any other SRV question is a zone's, answered from what its author wrote.

// srvLabel is the label SRV names sit under, below the services zone.
const srvLabel = "srv"

// underSrv reports whether name is at or under the label SRV names sit under, and
// what is below it.
func (s *Service) underSrv(name string) (below string, ok bool) {
	svc := s.from.services
	if svc == nil {
		return "", false
	}
	label := srvLabel + "." + svc.Zone
	if name == label {
		return "", true
	}
	below, ok = strings.CutSuffix(name, "."+label)
	return below, ok
}

// answerSrv answers a name at or under the SRV names' label. The label itself is an
// empty non-terminal, never NXDOMAIN: a resolver minimising what it asks asks it
// first, and an absence there would hide every SRV name below. Nothing is named
// below an SRV name.
func (s *Service) answerSrv(ctx context.Context, reply *dns.Msg, below, name string, q dns.Question) *dns.Msg {
	switch {
	case below == "":
		return reply
	case strings.Contains(below, "."):
		reply.Rcode = dns.RcodeNameError
		return reply
	}
	return s.answerSrvName(ctx, reply, below, name, q)
}

// answerSrvName answers a question about the SRV name of id: its SRV records, or the
// addresses of the nodes holding the proxy's socket. A proxy no node holds is
// SERVFAIL, since unserved is not absent, and any other type is no data.
func (s *Service) answerSrvName(ctx context.Context, reply *dns.Msg, id, name string, q dns.Question) *dns.Msg {
	nodes, err := s.served(ctx, id)
	if err != nil || len(nodes) == 0 {
		reply.Rcode = dns.RcodeServerFailure
		return reply
	}
	switch q.Qtype {
	case dns.TypeSRV:
		s.srvRecords(reply, nodes, id, name, q.Name)
	case dns.TypeA:
		reply.Answer = s.records(nodes, q.Name, false)
	case dns.TypeAAAA:
		reply.Answer = s.records(nodes, q.Name, true)
	}
	return reply
}

// srvRecords is one SRV record per node holding id's socket, at its port, the
// target's addresses riding along so a client does not pay a second round trip for
// what this server has in hand.
func (s *Service) srvRecords(reply *dns.Msg, nodes []node, id, name, qname string) {
	ttl := s.ttlSeconds()
	target := dns.Fqdn(name)
	for _, n := range nodes {
		port := portOf(n, id)
		if port == 0 {
			continue
		}
		reply.Answer = append(reply.Answer, &dns.SRV{
			Hdr:      dns.RR_Header{Name: qname, Rrtype: dns.TypeSRV, Class: dns.ClassINET, Ttl: ttl},
			Priority: 0,
			Weight:   weightOf(n.Load),
			Port:     port,
			Target:   target,
		})
		reply.Extra = append(reply.Extra, s.records([]node{n}, target, false)...)
		reply.Extra = append(reply.Extra, s.records([]node{n}, target, true)...)
		if len(reply.Answer) >= s.cfg.MaxRecords {
			break
		}
	}
	if len(reply.Answer) == 0 {
		reply.Rcode = dns.RcodeServerFailure
	}
}

// portOf is the port this node holds id's socket at, or zero.
func portOf(n node, id string) uint16 {
	for _, sock := range n.Sockets {
		if sock.Host == id {
			return sock.Port
		}
	}
	return 0
}

// weightOf turns a load into an SRV weight.
//
// SRV WEIGHT IS PROPORTIONAL SHARE AMONG EQUAL PRIORITIES, so an idle node
// should get a bigger number than a busy one — the inverse of load. A saturated
// node keeps weight 1 rather than 0, because RFC 2782 treats zero as "use only
// if nothing else is available", and this server already refuses to return a
// node it does not want traffic on: not-ready nodes are filtered out entirely,
// so anything still in the list IS an acceptable answer.
func weightOf(load float64) uint16 {
	w := int((1 - load) * 100)
	if w < 1 {
		return 1
	}
	return uint16(w)
}
