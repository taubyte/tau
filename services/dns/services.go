package dns

import (
	"context"
	"slices"
	"strings"

	"github.com/miekg/dns"
)

// The cloud's own services by name: `<service>.tau.<cloud>`, e.g.
// `auth.tau.example.com`, <cloud> the cloud's root domain. A service is one label
// under tau.<cloud>.
//
// The addresses are the nodes placement advises for the name, from those reporting
// the service, the least loaded first. A known service nobody reports is SERVFAIL:
// unserved is not absent. Any other name under the zone is NXDOMAIN, since nothing
// but a service, an SRV name and the ACME challenge (answered before) is ever named
// there, unless it is under the generated names' zone, where it may be a project's
// and carries on to them.

// Services is the zone the cloud's services are named under and the services that
// may be.
type Services struct {
	// Zone is tau.<cloud> (service.Zone).
	Zone string

	// Names are the services this cloud knows how to run that clients reach at
	// their name, sorted. A name outside them is not a service.
	Names []string
}

// servicesIn is the cloud's services named under zone, none without a zone or a
// service to name.
func servicesIn(zone string, names []string) *Services {
	if zone = zoneName(zone); zone == "" || len(names) == 0 {
		return nil
	}
	names = slices.Clone(names)
	slices.Sort(names)
	return &Services{Zone: zone, Names: slices.Compact(names)}
}

// answerService answers a service's name, or reports false when the name is
// not one this function speaks for.
func (s *Service) answerService(ctx context.Context, reply *dns.Msg, name string, q dns.Question) bool {
	svc := s.from.services
	if svc == nil {
		return false
	}
	label, ok := strings.CutSuffix(name, "."+svc.Zone)
	if !ok || label == "" {
		return false
	}
	if _, known := slices.BinarySearch(svc.Names, label); strings.Contains(label, ".") || !known {
		if g := s.from.generated; g != nil && (name == g.Zone || strings.HasSuffix(name, "."+g.Zone)) {
			return false // possibly a project's: see the file doc
		}
		reply.Rcode = dns.RcodeNameError
		return true
	}
	if q.Qtype != dns.TypeA && q.Qtype != dns.TypeAAAA {
		return true
	}
	nodes, err := s.advised(ctx, name, label)
	if err != nil || len(nodes) == 0 {
		reply.Rcode = dns.RcodeServerFailure
		return true
	}
	reply.Answer = s.records(nodes, q.Name, q.Qtype == dns.TypeAAAA)
	return true
}
