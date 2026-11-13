package dns

import (
	"errors"
	"slices"
	"strings"

	"github.com/miekg/dns"
)

// The cloud's own services by name: `<service>.tau.<cloud>`, e.g.
// `auth.tau.example.com`, <cloud> the cloud's root domain (D108). A service is one
// label under tau.<cloud>.
//
// The addresses are the nodes reporting the service in discovery. A known service
// nobody reports is SERVFAIL: unserved is not absent. Any other name under the zone
// is NXDOMAIN, since nothing but a service and its ACME challenge (answered before)
// is ever named there, unless it is under the generated names' zone, where it may be
// a project's and carries on to them.

// Services is the zone the cloud's services are named under and the services that
// may be.
type Services struct {
	// Zone is tau.<cloud> (cm.ServicesZone).
	Zone string

	// Names are the services this cloud knows how to run. A name outside them
	// is not a service, whatever discovery happens to carry.
	Names []string
}

// ErrBadServices is a services zone missing its zone or its names.
var ErrBadServices = errors.New("dns: a services zone needs a zone and the services named under it")

// withServices answers `<service>.<zone>` with the nodes running it.
func withServices(s Services) option {
	return func(o *options) error {
		s.Zone = strings.ToLower(strings.Trim(s.Zone, "."))
		if s.Zone == "" || len(s.Names) == 0 {
			return ErrBadServices
		}
		s.Names = slices.Clone(s.Names)
		o.services = &s
		return nil
	}
}

// answerService answers a service's name, or reports false when the name is
// not one this function speaks for.
func (s *Service) answerService(reply *dns.Msg, name string, q dns.Question) bool {
	svc := s.opts.services
	if svc == nil {
		return false
	}
	label, ok := strings.CutSuffix(name, "."+svc.Zone)
	if !ok || label == "" {
		return false
	}
	if strings.Contains(label, ".") || !slices.Contains(svc.Names, label) {
		if g := s.opts.generated; g != nil && (name == g.Zone || strings.HasSuffix(name, "."+g.Zone)) {
			return false // possibly a project's: see the file doc
		}
		reply.Rcode = dns.RcodeNameError
		return true
	}

	nodes := s.opts.router.Route(label, s.cfg.MaxAge)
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
