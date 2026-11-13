package dns

import (
	"context"
	"errors"
	"strings"

	"github.com/miekg/dns"
)

// DNS-01: the TXT records of `_acme-challenge.<name>` for a name in the cloud's
// zone, read at query time from the cm service's challenge cache.
//
// It is answered before everything else for the name, since `_acme-challenge` sits
// where a generated name's labels do. A reader that cannot answer, or holds no value
// yet, is SERVFAIL: "no record" would fail the order.

// Challenges reads the DNS-01 values being presented for a name.
type Challenges interface {
	Challenges(ctx context.Context, fqdn string) ([]string, error)
}

// ErrBadChallenges is a challenge source missing its zone or its reader.
var ErrBadChallenges = errors.New("dns: DNS-01 answers need the cloud's zone and a reader of them")

const challengeLabel = "_acme-challenge."

type challenges struct {
	zones  []string
	reader Challenges
}

// withChallenges answers `_acme-challenge.<name>` TXT for names in zones: the
// cloud's generated zone, and tau.<cloud> its own services are named under (D108).
func withChallenges(reader Challenges, zones ...string) option {
	return func(o *options) error {
		var clean []string
		for _, z := range zones {
			if z = strings.ToLower(strings.Trim(z, ".")); z != "" {
				clean = append(clean, z)
			}
		}
		if len(clean) == 0 || reader == nil {
			return ErrBadChallenges
		}
		o.challenges = &challenges{zones: clean, reader: reader}
		return nil
	}
}

// covers reports whether fqdn is one of the zones or under one.
func (c *challenges) covers(fqdn string) bool {
	for _, z := range c.zones {
		if fqdn == z || strings.HasSuffix(fqdn, "."+z) {
			return true
		}
	}
	return false
}

// answerChallenge answers a DNS-01 name, or reports false when name is not one.
func (s *Service) answerChallenge(ctx context.Context, reply *dns.Msg, name string, q dns.Question) bool {
	c := s.opts.challenges
	if c == nil {
		return false
	}
	fqdn, ok := strings.CutPrefix(name, challengeLabel)
	if !ok || !c.covers(fqdn) {
		return false
	}
	if q.Qtype != dns.TypeTXT {
		return true
	}
	values, err := c.reader.Challenges(ctx, fqdn)
	if err != nil || len(values) == 0 {
		reply.Rcode = dns.RcodeServerFailure
		return true
	}
	for _, v := range values {
		reply.Answer = append(reply.Answer, &dns.TXT{
			// NO TTL: the set changes with every order, and a resolver
			// holding the set an earlier order was proved with fails the
			// next one proving the same name.
			Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 0},
			Txt: []string{v},
		})
	}
	return true
}
