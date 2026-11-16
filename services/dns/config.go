package dns

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/taubyte/tau/services/dns/zone"
	placements "github.com/taubyte/tau/services/placement"
)

// Config is what an operator declared: values written in yaml, so it decodes,
// marshals and round-trips. Where answers come from is the node's (host.go).
type Config struct {
	// Listen is where this node's server answers, e.g. ":53" or "127.0.0.1:5353".
	// Default DefaultListen: 53 is the one port a resolver dials by convention.
	Listen string

	// TTL is what this server tells resolvers about how long to cache an
	// answer. Default 30s.
	//
	// IT IS A PROMISE ABOUT HOW FAST A CHANGE PROPAGATES, and it is the reason
	// it is not larger. A node that stops serving a name drops out of discovery
	// within a couple of report intervals, but a resolver holding a 300s
	// answer keeps sending clients at it for five minutes regardless. The
	// whole point of routing from live measurements is lost at the cache.
	TTL time.Duration

	// NodeZone is the suffix under which each node gets a name, e.g.
	// "nodes.example.com" — a node's own name is "<peer-id>.<NodeZone>".
	//
	// SRV EXISTS BECAUSE A RECORDS CANNOT CARRY A PORT, and an SRV record's
	// target is a NAME, not an address (RFC 2782). So answering SRV means
	// minting a name per node and being able to resolve it, which is what this
	// zone is for. A peer id is alphanumeric and around fifty characters, so it
	// fits a DNS label without encoding.
	//
	// Empty disables SRV: the server answers NOERROR with no records rather
	// than inventing a zone, because a target in a zone nobody delegated is an
	// answer that resolves to nothing.
	NodeZone string

	// MaxRecords caps how many addresses go into one answer. Default 8.
	//
	// A fleet of two hundred nodes serving one popular name would otherwise
	// produce an answer that does not fit a UDP datagram, and truncation sends
	// every resolver back over TCP — a cost paid on every query to punish a
	// name for being popular.
	MaxRecords int

	// CAA are the certificate authorities each zone the operator names lets
	// issue, answered as `0 issue "<issuer>"` for the zone and every name
	// under it — the cloud's own zone, whose certificates a node issues by
	// ACME. Every name, not only the apex: a CA climbs from the name it
	// issues for, and a SERVFAIL on the way (a name nothing serves) is a
	// refusal to issue.
	CAA []CAA
}

// CAA is one zone and the CA domain allowed to issue for it, e.g.
// {Zone: "g.example.com", Issuer: "letsencrypt.org"}.
type CAA struct {
	Zone   string
	Issuer string
}

// Defaults.
const (
	DefaultListen     = ":53"
	DefaultTTL        = 30 * time.Second
	DefaultMaxRecords = 8
)

// parts is what dns answers from, each built from its host by Start: the nodes
// discovery finds, placement's advice, the zones of the projects the worker beside it
// holds, the cloud's generated names and services, and the DNS-01 values a cm node
// presents.
type parts struct {
	peers      discovered
	advice     *placements.Client
	zones      *zone.Zones
	generated  *Generated
	services   *Services
	challenges *challenges
}

// zoneName is a zone as it is compared: lower case, without its dots at either end.
func zoneName(z string) string { return strings.ToLower(strings.Trim(z, ".")) }

func (c Config) withDefaults() (Config, error) {
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.TTL == 0 {
		c.TTL = DefaultTTL
	}
	if c.MaxRecords == 0 {
		c.MaxRecords = DefaultMaxRecords
	}
	c.CAA = slices.Clone(c.CAA)
	for i, caa := range c.CAA {
		caa.Zone = strings.ToLower(strings.Trim(caa.Zone, "."))
		if caa.Zone == "" || caa.Issuer == "" {
			return Config{}, fmt.Errorf("dns: a caa record needs a zone and an issuer, got %+v", c.CAA[i])
		}
		c.CAA[i] = caa
	}
	if c.TTL < 0 || c.MaxRecords < 1 {
		return Config{}, fmt.Errorf("dns: ttl %s and %d records: an answer needs a positive budget for both",
			c.TTL, c.MaxRecords)
	}
	return c, nil
}
