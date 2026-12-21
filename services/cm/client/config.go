package client

import (
	"errors"
	"fmt"
	"strings"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme"
)

// The challenge types a zone can be proved by.
const (
	ChallengeDNS  = "dns-01"
	ChallengeHTTP = "http-01"
)

// ChallengeTTL is how long a DNS-01 value lives unless withdrawn first.
const ChallengeTTL = 10 * time.Minute

var (
	ErrNoHost       = errors.New("cm: a service needs a host")
	ErrNoChallenges = errors.New("cm: DNS-01 needs a store to hold its values in")
	ErrNoZone       = errors.New("cm: issuance needs the cloud's zone")
	ErrNotZone      = errors.New("cm: only names in the cloud's zone are issued")
	ErrUnproven     = errors.New("cm: the domain is not proven to be the project's")
	ErrDisabled     = acme.ErrDisabled
)

// HostConfig is what cm, and a service using it, reads off its instance: the
// cloud's zone and the cloud-wide `cm:` keys.
type HostConfig struct {
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
	CM        Config `yaml:"cm,omitempty"`
}

// Config is what an operator writes under the node's `cm:`.
type Config struct {
	// Certificate is how the cloud issues its TLS certificates.
	Certificate CertificateConfig `yaml:"certificate"`

	// Resolver is the DNS server, as host:port, a custom domain's proof is looked
	// up at. Empty is the machine's own resolver.
	Resolver string `yaml:"resolver,omitempty"`

	// Revisions is how many of a deployment's revisions the region keeps, set
	// when the region is made. Zero is DefaultRevisions.
	Revisions int `yaml:"revisions,omitempty"`
}

// CertificateConfig is the ACME CA and what is issued from it.
type CertificateConfig struct {
	// ACME is the CA issued from: Let's Encrypt unless a directory is named,
	// with an external account binding when the CA wants one.
	ACME pkgcertificate.ACME `yaml:"acme"`

	// Wildcard issues `*.<zone>` by DNS-01 and answers every one-label name
	// under the zone — the cloud's services — with it.
	Wildcard bool `yaml:"wildcard"`

	// Challenge is how a name in the zone is proved: ChallengeDNS, the
	// default, for a cloud whose dns nodes answer its zone, or ChallengeHTTP
	// for one whose zone is served elsewhere and points at its gateways. A
	// wildcard is DNS-01 or nothing.
	Challenge string `yaml:"challenge"`

	// Zone is the cloud's fqdn: the node's cloudfqdn, filled by whoever builds a client.
	Zone string `yaml:"-"`

	// Services is tau.<cloud>, the zone the cloud's own services are named under
	// (D108): each name under it is certified on its own. Filled as Zone is.
	Services string `yaml:"-"`
}

// Normalised checks c and fills its defaults.
func (c CertificateConfig) Normalised() (CertificateConfig, error) {
	if err := acme.Check(c.ACME); err != nil {
		return c, fmt.Errorf("cm: %w", err)
	}
	c.Zone = strings.ToLower(strings.Trim(c.Zone, "."))
	c.Services = strings.ToLower(strings.Trim(c.Services, "."))
	if c.Zone == "" {
		return c, ErrNoZone
	}
	switch c.Challenge {
	case "":
		c.Challenge = ChallengeDNS
	case ChallengeDNS:
	case ChallengeHTTP:
		if c.Wildcard {
			return c, errors.New("cm: a wildcard is proved by dns-01 only")
		}
	default:
		return c, fmt.Errorf("cm: challenge %q is neither %s nor %s", c.Challenge, ChallengeDNS, ChallengeHTTP)
	}
	return c, nil
}

// Normal spells a name the way every key and order does.
func Normal(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

// InZone is the zone, a name under it, or its wildcard; or a name under the
// services' zone.
func (c CertificateConfig) InZone(name string) bool {
	bare := strings.TrimPrefix(name, "*.")
	return bare == c.Zone || strings.HasSuffix(bare, "."+c.Zone) || c.Services != "" && strings.HasSuffix(name, "."+c.Services)
}

// Served is the certificate that answers name: the wildcard, when there is
// one and name is one label under the zone, and name's own otherwise.
func (c CertificateConfig) Served(name string) string {
	if c.Wildcard {
		if label, ok := strings.CutSuffix(name, "."+c.Zone); ok && label != "" && !strings.Contains(label, ".") {
			return "*." + c.Zone
		}
	}
	return name
}

// Under is name, or a name below zone.
func Under(zone, name string) bool {
	return zone != "" && (name == zone || strings.HasSuffix(name, "."+zone))
}

// Locator is where a caller finds cm: the nodes running it, the caller's own first
// when it runs cm.
type Locator interface {
	Peers() []libp2ppeer.ID
}

// On is cm as the instance h finds it, asked at call time: the nodes its finder
// names.
func On(h service.Host) Locator { return located{h} }

type located struct{ h service.Host }

func (l located) Peers() []libp2ppeer.ID { return l.h.Find(Protocol).Known() }

type closer func() error

func (c closer) Close() error { return c() }
