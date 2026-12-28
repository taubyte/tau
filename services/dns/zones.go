package dns

import (
	"context"
	"strconv"
	"strings"

	"github.com/miekg/dns"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/dns/zone"
)

// zones.go answers the zones projects declare: the records an author wrote, the
// names a zone points at a gateway or a proxy, and the zone's resolver for the rest.
//
// # The zone is the whole statement
//
// A name in a hosted zone exists because the zone says so: written down as a
// record, pointed at a resource, or answered by the zone's resolver. A name it says
// none of is NXDOMAIN, except one with a name of the zone below it, which is an
// empty non-terminal: a resolver minimising query names (RFC 9156) asks each on the
// way down, and NXDOMAIN would cut off every name below (RFC 8020).
//
// # An authored record wins
//
// It is the more specific statement: somebody wrote it down, about that exact
// name, on purpose. It is also the only way this cloud answers a type it cannot
// route: MX, TXT, CNAME, NS, CAA. A project that moves its domain here and loses
// its mail records has not moved its domain.
//
// # It is parsed per query, and per line
//
// A zone is a handful of lines and parsing them costs less than the cache
// invalidation would: a deploy changes the records, and a parsed copy held
// behind a TTL would answer with the old ones for as long as that TTL says.
// Whoever backs this is free to cache the PROJECT, which is where the expense
// actually is.
//
// PER LINE, because a zone parser stops at the first syntax error and loses
// every good line after it — so one typo would take a whole zone off the air.

// answerZone answers name from in, the hosted zone that covers it.
func (s *Service) answerZone(ctx context.Context, reply *dns.Msg, in *zone.Covered, name string, q dns.Question) *dns.Msg {
	at, below := s.declared(in, q.Name)
	for _, rr := range at {
		if rr.Header().Rrtype == q.Qtype {
			reply.Answer = append(reply.Answer, rr)
		}
	}
	if len(reply.Answer) > 0 {
		return reply
	}
	if q.Qtype == dns.TypeCAA {
		if records := s.caa(name, q.Name); records != nil {
			reply.Answer = records
			return reply
		}
	}

	// A NAME THE ZONE POINTS AT A RESOURCE is answered by the nodes serving it:
	// unserved, not absent, when none is.
	injected := in.Injected(name)
	if len(injected) > 0 && (q.Qtype == dns.TypeA || q.Qtype == dns.TypeAAAA) {
		nodes, err := s.serving(ctx, name, injected[0].Kind)
		if err != nil || len(nodes) == 0 {
			reply.Rcode = dns.RcodeServerFailure
			return reply
		}
		reply.Answer = s.records(nodes, q.Name, q.Qtype == dns.TypeAAAA)
		return reply
	}

	// THEN THE ZONE'S RESOLVER, for what the zone does not say itself: a record an
	// author can read in their own repository is not overridden by code, and asking
	// first would put a component start on every query the zone already answers.
	answer, err := s.resolved(ctx, in, q)
	switch {
	case err != nil:
		// A RESOLVER THAT FAILED HAS SAID NOTHING, about the name or about the type:
		// NXDOMAIN and NOERROR with nothing are both cached as an absence.
		reply.Rcode = dns.RcodeServerFailure
		return reply
	case answer != nil && answer.Exists:
		reply.Answer = s.resolvedRecords(in.Zone.Fqdn, q.Name, answer.Records)
		return reply
	}

	// WHAT THE ZONE NAMES AT ANOTHER TYPE, OR BELOW, EXISTS: NOERROR with nothing.
	if len(at) > 0 || len(injected) > 0 || below || in.Below(name) {
		return reply
	}
	reply.Rcode = dns.RcodeNameError
	return reply
}

// serving is the nodes answering on a name a zone points at a resource of kind: the
// proxies holding a socket for it, or the gateways, those holding its certificate
// first.
func (s *Service) serving(ctx context.Context, name, kind string) ([]node, error) {
	if kind == specs.KindProxy {
		return s.served(ctx, name)
	}
	return s.advised(ctx, name, service.Gateway)
}

// resolved asks the zone's resolver about one question: nil with no error when the
// zone names none, or when the type has no name a guest could match on.
func (s *Service) resolved(ctx context.Context, in *zone.Covered, q dns.Question) (*invoke.Resolution, error) {
	kind, ok := dns.TypeToString[q.Qtype]
	if !ok {
		return nil, nil
	}
	return s.from.zones.Resolve(ctx, in, invoke.Question{Name: strings.ToLower(dns.Fqdn(q.Name)), Type: kind})
}

// resolvedRecords parses what a resolver answered, through the SAME path the
// records take -- one dns.NewRR per line under the zone's $ORIGIN.
//
// THE APEX COMES FROM THE ZONE AND NOT THE ANSWER, because a resolver answers in
// lines relative to the zone it belongs to and has no business naming a
// different one. A line that resolves to some other name is dropped.
func (s *Service) resolvedRecords(apex, qname string, lines []string) []dns.RR {
	at, _ := s.parsed(apex, qname, lines)
	return at
}

// declared is every record an author wrote at this exact name, and whether one is
// written below it.
func (s *Service) declared(in *zone.Covered, qname string) ([]dns.RR, bool) {
	return s.parsed(in.Zone.Fqdn, qname, in.Zone.Records)
}

// parsed is the lines under apex that are at qname, and whether one is below it.
func (s *Service) parsed(apex, qname string, lines []string) (at []dns.RR, below bool) {
	if len(lines) == 0 {
		return nil, false
	}
	want := dns.Fqdn(qname)
	suffix := "." + want
	origin := "$ORIGIN " + dns.Fqdn(apex) + "\n$TTL " + strconv.FormatUint(uint64(s.ttlSeconds()), 10) + "\n"
	for _, line := range lines {
		// ONE LINE AT A TIME, AND THAT IS THE WHOLE REASON THIS IS NOT A ZONE
		// PARSER. A zone parser stops at the first syntax error and every good
		// line after it is lost — so one typo would take a zone off the air,
		// which is worse than one record missing. The author is the only party
		// who can fix either.
		rr, err := dns.NewRR(origin + line)
		if err != nil || rr == nil {
			continue
		}
		owner := rr.Header().Name
		switch {
		case strings.EqualFold(owner, want):
			at = append(at, rr)
		case len(owner) > len(suffix) && strings.EqualFold(owner[len(owner)-len(suffix):], suffix):
			below = true
		}
	}
	return at, below
}
