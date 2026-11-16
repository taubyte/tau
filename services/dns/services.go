package dns

import (
	"maps"
	"strings"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/miekg/dns"
)

// The cloud's own services by name: `<service>.tau.<cloud>`, e.g.
// `auth.tau.example.com`, <cloud> the cloud's root domain (D108). A service is one
// label under tau.<cloud>.
//
// The addresses are the nodes libp2p discovery finds serving the service's protocol.
// A known service nobody serves is SERVFAIL: unserved is not absent. Any other name under the zone
// is NXDOMAIN, since nothing but a service and its ACME challenge (answered before)
// is ever named there, unless it is under the generated names' zone, where it may be
// a project's and carries on to them.

// Services is the zone the cloud's services are named under and the services that
// may be.
type Services struct {
	// Zone is tau.<cloud> (service.Zone).
	Zone string

	// Protocols are the services this cloud knows how to run, by name, each with
	// the protocol discovery finds it by. A name outside them is not a service.
	Protocols map[string]protocol.ID
}

// servicesIn is the cloud's services named under zone, none without a zone or a
// service to name.
func servicesIn(zone string, protocols map[string]protocol.ID) *Services {
	if zone = zoneName(zone); zone == "" || len(protocols) == 0 {
		return nil
	}
	return &Services{Zone: zone, Protocols: maps.Clone(protocols)}
}

// answerService answers a service's name, or reports false when the name is
// not one this function speaks for.
func (s *Service) answerService(reply *dns.Msg, name string, q dns.Question) bool {
	svc := s.from.services
	if svc == nil {
		return false
	}
	label, ok := strings.CutSuffix(name, "."+svc.Zone)
	if !ok || label == "" {
		return false
	}
	id, known := svc.Protocols[label]
	if strings.Contains(label, ".") || !known {
		if g := s.from.generated; g != nil && (name == g.Zone || strings.HasSuffix(name, "."+g.Zone)) {
			return false // possibly a project's: see the file doc
		}
		reply.Rcode = dns.RcodeNameError
		return true
	}

	nodes := s.from.peers.Serving(id)
	if len(nodes) == 0 {
		reply.Rcode = dns.RcodeServerFailure
		return true
	}
	switch q.Qtype {
	case dns.TypeA:
		reply.Answer = s.records(nodes, q.Name, false)
	case dns.TypeAAAA:
		reply.Answer = s.records(nodes, q.Name, true)
	}
	return true
}
