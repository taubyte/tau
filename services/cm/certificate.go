// The certificate half of the cm service.
//
// # What is kept, and where
//
// cm's database is one musql database on a raft group of cm's nodes (tables.go). A
// certificate's chain is public, one row per issuance, so two issuances never
// overwrite each other and the newest is the one expiring last. Its private key and
// the ACME account key are secrets, sealed in cm's database too (sealed.go), with
// keys the keyring holds.
//
// # Who orders
//
// The cm node leading cm's database, when a node asks any cm node for a name's
// certificate and none is kept, or the newest is due. It makes the key, places the
// order, keeps the key and then the chain, and hands the node the certificate,
// chain and key; a node never holds a key cm did not give it. One node orders, so
// the cloud places one order per name at a time, and every node holding the name is
// told of the issuance.
//
// # The account
//
// One account for the whole cloud, its key minted by the first cm node that orders
// and kept as AccountSecret. HTTP-01 therefore stores nothing: any gateway answers
// any token from the account's thumbprint, which cm gives it.
//
// # DNS-01
//
// A DNS-01 value is a pkg/cache entry with a lifetime of ChallengeTTL, one per
// presentation, in the replicated cache every cm and dns node holds a copy of in
// memory (Challenges).
package cm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"crypto"
	"sync"
	"sync/atomic"

	"github.com/libp2p/go-libp2p/core/host"
	"golang.org/x/sync/singleflight"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/pkg/secrets"
)

const (

	// AccountSecret is the name the cloud's ACME account key's versions are kept
	// under, PEM.
	AccountSecret = "acme-account"

	// The keys cm seals under: the cloud's own keys, and certificates' keys.
	cloudKey = "cloud"
	leafKey  = "leaf"
	// leafPrefix is what a certificate key's secret is named by.
	leafPrefix = "leaf/"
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
	ErrNoDB         = errors.New("cm: a service needs a database")
	ErrNoChallenges = errors.New("cm: DNS-01 needs a store to hold its values in")
	ErrNoZone       = errors.New("cm: issuance needs the cloud's zone")
	ErrNotZone      = errors.New("cm: only names in the cloud's zone are issued")
	ErrNotKept      = errors.New("cm: nothing is kept for that name")
	ErrDisabled     = acme.ErrDisabled
)

// Config is what an operator writes under the node's `cm:`.
type Config struct {
	// Certificate is how the cloud issues its TLS certificates.
	Certificate CertificateConfig `yaml:"certificate"`

	// Resolver is the DNS server, as host:port, a custom domain's proof is looked
	// up at. Empty is the machine's own resolver.
	Resolver string `yaml:"resolver,omitempty"`

	// Revisions is how many of a deployment's revisions the region keeps, set
	// when the region is made. Zero is settings.DefaultRevisions.
	Revisions int `yaml:"revisions,omitempty"`
}

// resolver is what a custom domain's TXT proof is looked up through.
func (c Config) resolver() (Resolver, error) {
	if c.Resolver == "" {
		return net.DefaultResolver, nil
	}
	if _, _, err := net.SplitHostPort(c.Resolver); err != nil {
		return nil, fmt.Errorf("cm: resolver %q is not a host:port: %w", c.Resolver, err)
	}
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, c.Resolver)
	}}, nil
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

// normalised checks c and fills its defaults.
func (c CertificateConfig) normalised() (CertificateConfig, error) {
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

// normal spells a name the way every key and order does.
func normal(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

// inZone is the zone, a name under it, or its wildcard; or a name under the
// services' zone.
func (c CertificateConfig) inZone(name string) bool {
	bare := strings.TrimPrefix(name, "*.")
	return bare == c.Zone || strings.HasSuffix(bare, "."+c.Zone) || c.Services != "" && strings.HasSuffix(name, "."+c.Services)
}

// served is the certificate that answers name: the wildcard, when there is
// one and name is one label under the zone, and name's own otherwise.
func (c CertificateConfig) served(name string) string {
	if c.Wildcard {
		if label, ok := strings.CutSuffix(name, "."+c.Zone); ok && label != "" && !strings.Contains(label, ".") {
			return "*." + c.Zone
		}
	}
	return name
}

// Option configures a Store.
type Option func(*Store)

// WithClock injects the clock. Tests use it.
func WithClock(now func() time.Time) Option { return func(s *Store) { s.now = now } }

// WithStoreLogger is where what no caller waits on is said.
func WithStoreLogger(logf func(string, ...any)) Option { return func(s *Store) { s.logf = logf } }

// Store hosts the certificate store, and orders what it keeps.
type Store struct {
	cfg  CertificateConfig
	host host.Host
	db   *raftsql.Database
	// group is who writes: the database's group.
	group raft.Cluster
	// made is set once the tables exist.
	made   atomic.Bool
	now    func() time.Time
	logf   func(string, ...any)
	server *rpc.Server

	resolver   Resolver
	secrets    *secrets.Secrets
	domain     *secrets.Minted[domainKey]
	account    *secrets.Minted[crypto.Signer]
	challenges *Challenges

	issueMu sync.Mutex
	issuer  *acme.Issuer
	flight  singleflight.Group

	// custom is the project and zone of each name being ordered outside the
	// cloud's zone; renewing is each name a renewal is being ordered for behind a
	// certificate still handed out.
	mu       sync.Mutex
	custom   map[string]custom
	renewing map[string]bool

	// watches is the readers' sessions over the certificates they cache, told of
	// every commit cm's database applies (pkg/protocolcache).
	watches *protocolcache.Server

	// genesis closes once what genesis.yaml carries for cm is kept; nil when it
	// carries nothing for this node.
	genesis chan struct{}

	// ctx is the store's life: an order is the cloud's, and ends with the store.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// custom is the project and zone a name outside the cloud's zone is ordered for.
type custom struct{ project, zone string }

// Open is cm's store on its instance h, over its database db: its keys sealed there
// too, under keys the keyring h's discovery finds holds, and its DNS-01 values
// presented in challenges (nil where nothing is proved by DNS-01). The nodes caching
// a certificate are told of a newer one through the database's changes, which the
// opener hands the store (Changed, Reset).
func Open(h service.Host, db *raftsql.Database, whole Config, challenges *Challenges, opts ...Option) (*Store, error) {
	switch {
	case h == nil:
		return nil, ErrNoHost
	case db == nil:
		return nil, ErrNoDB
	}
	// A CLOUD THAT ISSUES NO CERTIFICATE STILL PROVES ITS DOMAINS, so the
	// certificate half is checked only when it is on.
	cfg := whole.Certificate
	if cfg.ACME.Enabled {
		var err error
		if cfg, err = cfg.normalised(); err != nil {
			return nil, err
		}
	} else if cfg.Zone = normal(cfg.Zone); cfg.Zone == "" {
		return nil, ErrNoZone
	}
	resolver, err := whole.resolver()
	if err != nil {
		return nil, err
	}
	s := &Store{
		cfg: cfg, host: h.Peer().Host(), db: db, group: db.Group(), now: time.Now, logf: func(string, ...any) {}, resolver: resolver,
		challenges: challenges,
		custom:     map[string]custom{}, renewing: map[string]bool{},
		watches: protocolcache.NewServer(protocolcache.DefaultLimits, nil),
	}
	for _, opt := range opts {
		opt(s)
	}
	kept, err := secrets.New(secrets.OnHost(h), sealed{s}, Name, secrets.WithGenesisFallback())
	if err != nil {
		return nil, err
	}
	s.secrets = kept
	s.domain = secrets.NewMinted[domainKey](kept, cloudKey, DomainSecret, domainKind{})
	s.account = secrets.NewMinted[crypto.Signer](kept, cloudKey, AccountSecret, accountKind{})
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s, nil
}

// Start answers on Protocol.
func (s *Store) Start(ctx context.Context) error {
	server, err := rpc.Listen(ctx, s.host, Protocol, s.mount())
	if err != nil {
		return err
	}
	s.server = server
	return nil
}

// Changed and Reset are cm's database's changes: every commit it applies, told to
// the sessions bound to what it changed (raftsql.Changes).
func (s *Store) Changed(key string) { s.watches.Changed(key) }
func (s *Store) Reset()             { s.watches.Reset() }

// Close stops the listener, the orders, the sessions and the secrets.
func (s *Store) Close() error {
	if s.cancel == nil {
		return nil
	}
	s.cancel()
	s.wg.Wait()
	s.cancel = nil
	s.watches.Close()
	errs := []error{s.secrets.Close()}
	if s.server != nil {
		errs = append(errs, s.server.Close())
	}
	return errors.Join(errs...)
}
