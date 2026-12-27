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
// The cloud's own names are kept by name. A project's certificate is kept by the
// project and the certificate's id (held.go): ordered for exactly the names a
// deployment declares, or uploaded through control and served while it covers them.
//
// # Who orders
//
// The cm node leading cm's database, when a node asks any cm node for a name's or a
// project certificate's certificate and none is kept, or the newest is due. It makes
// the key, places the order, keeps the key and then the chain, and hands the node
// the certificate, chain and key; a node never holds a key cm did not give it. One
// node orders, so the cloud places one order per certificate at a time, and every
// node holding it is told of the issuance.
//
// # The account
//
// One account for the whole cloud, its key minted by the first cm node that orders
// and kept as AccountSecret. It never leaves cm.
//
// # Challenges
//
// A DNS-01 value, and an HTTP-01 answer for a host and a token, is a pkg/cache
// entry with a lifetime of ChallengeTTL, in the replicated cache every cm and dns
// node holds a copy of in memory (Challenges): presented before the CA is told to
// look, withdrawn once it decided. A gateway answers a CA's HTTP-01 request only
// with what a cm node says is open for its host and token (Challenge), and 404s any
// other: a cm node missing it asks the node leading cm's database, which opened it.
package cm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"crypto"
	"sync"
	"sync/atomic"

	"github.com/libp2p/go-libp2p/core/host"
	"golang.org/x/sync/singleflight"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/certificate/acme"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	cmclient "github.com/taubyte/tau/services/cm/client"
	keyring "github.com/taubyte/tau/services/keyring/client"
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

var (
	ErrNoDB    = errors.New("cm: a service needs a database")
	ErrNotKept = errors.New("cm: nothing is kept for that name")
)

// resolverOf is what a custom domain's TXT proof is looked up through.
func resolverOf(c cmclient.Config) (Resolver, error) {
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

// Option configures a Store.
type Option func(*Store)

// WithClock injects the clock. Tests use it.
func WithClock(now func() time.Time) Option { return func(s *Store) { s.now = now } }

// WithStoreLogger is where what no caller waits on is said.
func WithStoreLogger(logf func(string, ...any)) Option { return func(s *Store) { s.logf = logf } }

// Store hosts the certificate store, and orders what it keeps.
type Store struct {
	cfg  cmclient.CertificateConfig
	host host.Host
	db   *raftsql.Database
	// group is who writes: the database's group.
	group raft.Cluster
	// made is set once the tables exist.
	made   atomic.Bool
	labels labeler
	now    func() time.Time
	logf   func(string, ...any)
	server *rpc.Server

	resolver   Resolver
	secrets    *keyring.Secrets
	domain     *keyring.Minted[domainKey]
	account    *keyring.Minted[crypto.Signer]
	challenges *cmclient.Challenges

	issueMu sync.Mutex
	issuer  *acme.Issuer
	flight  singleflight.Group

	// ordering is each project certificate being ordered, by what the issuer keeps
	// it under; renewing is each name or certificate a renewal is being ordered for
	// behind one still handed out.
	mu       sync.Mutex
	ordering map[string]declared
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

// Open is cm's store on its instance h, over its database db: its keys sealed there
// too, under keys the keyring h's discovery finds holds, and its challenges
// presented in challenges (nil where nothing is ordered). The nodes caching
// a certificate are told of a newer one through the database's changes, which the
// opener hands the store (Changed, Reset).
func Open(h service.Host, db *raftsql.Database, whole cmclient.Config, challenges *cmclient.Challenges, opts ...Option) (*Store, error) {
	switch {
	case h == nil:
		return nil, cmclient.ErrNoHost
	case db == nil:
		return nil, ErrNoDB
	}
	// A CLOUD THAT ISSUES NO CERTIFICATE STILL PROVES ITS DOMAINS, so the
	// certificate half is checked only when it is on.
	cfg := whole.Certificate
	if cfg.ACME.Enabled {
		var err error
		if cfg, err = cfg.Normalised(); err != nil {
			return nil, err
		}
	} else if cfg.Zone = cmclient.Normal(cfg.Zone); cfg.Zone == "" {
		return nil, cmclient.ErrNoZone
	}
	resolver, err := resolverOf(whole)
	if err != nil {
		return nil, err
	}
	s := &Store{
		cfg: cfg, host: h.Peer().Host(), db: db, group: db.Group(), labels: randomLabels{}, now: time.Now, logf: func(string, ...any) {}, resolver: resolver,
		challenges: challenges,
		ordering:   map[string]declared{}, renewing: map[string]bool{},
		watches: protocolcache.NewServer(protocolcache.DefaultLimits, nil),
	}
	for _, opt := range opts {
		opt(s)
	}
	kept, err := keyring.New(h.Peer()).Secrets(sealed{s}, Name, keyring.WithGenesisFallback())
	if err != nil {
		return nil, err
	}
	s.secrets = kept
	s.domain = keyring.NewMinted[domainKey](kept, cloudKey, DomainSecret, domainKind{})
	s.account = keyring.NewMinted[crypto.Signer](kept, cloudKey, AccountSecret, accountKind{})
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
