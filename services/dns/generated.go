package dns

import (
	"context"
	"errors"
	"strings"

	"github.com/miekg/dns"

	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// The cloud's own names: `<label>.<deployment>.<cloud>`, the hosts a project answers
// on without a zone of its own, under the label cm assigned its deployment. Any
// gateway serves one, so the addresses are the nodes reporting the gateway service,
// unless nodes report serving the name itself, as a proxy does each host it serves.
//
// Only a published name resolves; answering every name would make the zone a
// wildcard a CA would validate. Manifests' host index decides, as it does for
// the gateway, and a name it does not hold is NXDOMAIN.
//
// A generated name is `<label>.<deployment>[.<region>].<cloud>`, so every name above
// that depth is an empty non-terminal: a resolver minimising query names (RFC 9156)
// asks each on the way down, and NXDOMAIN would cut off every name below (RFC 8020).
// An unpublished name shallower than a generated one is NOERROR with no records;
// only one as deep or deeper is NXDOMAIN.

// Hosts is manifests' host index: which project answers on a name.
// manifests.ErrNoHost is the answer "nobody"; any other error is a manifests node
// that could not be asked.
//
// The node's manifests source satisfies it, the same read the gateway makes.
type Hosts interface {
	ResolveHost(ctx context.Context, fqdn string) (project, environment string, err error)
}

// Generated is the cloud's zone and what answers on it.
type Generated struct {
	// Zone is the cloud's fqdn, e.g. "tau.example.io": the node's cloudfqdn.
	Zone string

	// Hosts says which names under Zone are published.
	Hosts Hosts

	// Service is the name the gateway nodes report in discovery.
	Service string

	// Depth is how many labels below Zone a generated name has.
	Depth int
}

// GeneratedDepth is the labels below the cloud's zone of a generated name in a cloud
// with no regions: the resource's and the deployment's.
const GeneratedDepth = 2

// generatedIn is the cloud's names under zone in region, answered by service; none
// without a zone. A named region is one label more.
func generatedIn(zone, region string, hosts Hosts, service string) *Generated {
	if zone = zoneName(zone); zone == "" {
		return nil
	}
	depth := GeneratedDepth
	if region != "" && region != schema.DefaultRegion {
		depth++
	}
	return &Generated{Zone: zone, Hosts: hosts, Service: service, Depth: depth}
}

// answerGenerated answers a name under the cloud's zone, or reports false when
// the name is not one (no zone configured, outside it, or the apex itself, which
// is the operator's and carries on to everything else).
func (s *Service) answerGenerated(ctx context.Context, reply *dns.Msg, name string, q dns.Question) bool {
	g := s.from.generated
	if g == nil {
		return false
	}
	below, ok := strings.CutSuffix(name, "."+g.Zone)
	if !ok || below == "" {
		return false
	}

	_, _, err := g.Hosts.ResolveHost(ctx, name)
	switch {
	case errors.Is(err, manifests.ErrNoHost):
		if strings.Count(below, ".")+1 < g.Depth {
			return true // an empty non-terminal: see the file doc
		}
		reply.Rcode = dns.RcodeNameError
		return true
	case err != nil:
		// Manifests could not be asked, which says nothing about the name.
		reply.Rcode = dns.RcodeServerFailure
		return true
	}

	// A NAME A PROXY HOLDS A SOCKET FOR is answered by those proxies; else by the
	// gateways, which all serve it, those holding its certificate first. Only a
	// placement that said no proxy holds it lets the gateways answer: one that
	// could not be asked has not said so.
	nodes, err := s.served(ctx, name)
	if err == nil && len(nodes) == 0 {
		nodes, err = s.advised(ctx, name, g.Service)
	}
	if err != nil || len(nodes) == 0 {
		// Published, and nothing serving it is reporting, or placement could not
		// be asked: unserved, not absent.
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
