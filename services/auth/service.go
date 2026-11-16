// Package auth is v2's identity service, served to other tau nodes over p2p/rpc.
// It keeps this cloud's users (the configured admin, local users, and people signed
// in through a forge or OIDC provider), issues and verifies their tau tokens,
// brokers sign-in through the cloud's own OAuth apps, answers whether someone a
// forge vouched for is admitted, and keeps the project table (projects). auth.proto's
// package doc says what lives elsewhere.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	logging "github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/forge"
	"github.com/taubyte/tau/pkg/secrets"
	"github.com/taubyte/tau/services/auth/oidc"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/auth/projects"
	"github.com/taubyte/tau/services/auth/txn"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/cm/settings"
)

var serviceLog = logging.Logger("tau.auth.service")

func (s *Service) logs() *logging.ZapEventLogger {
	if s.log != nil {
		return s.log
	}
	return serviceLog
}

type Service struct {
	host host.Host

	// named is the certificate its door answers its name with.
	named *cm.Named
	// region is the region's settings, which say the T auth's database keeps.
	region *settings.Client

	identity Identity

	cfg    Config
	keys   *cloudKeys
	forges *forge.Registry
	http   *http.Client
	now    func() time.Time
	// hashing bounds concurrent Argon2 work: each is 64 MiB.
	hashing chan struct{}

	// stopGenesis ends keeping what genesis.yaml carries, when Close comes first.
	stopGenesis context.CancelFunc

	// projects is the project table, kept in the users' store.
	projects *projects.Table

	// db is auth's own musql database (D86, D95); orgs is its orgs, and orgServer
	// what serves them, sending a write to the auth node leading the database.
	db        *authDB
	tables    *txn.DB
	orgs      *orgs.Orgs
	orgServer *orgs.Server

	oidcMu    sync.Mutex
	providers map[string]*oidc.Provider

	// secrets is auth's sealed secrets: its keys, an operator's, and the links'
	// credentials.
	secrets *secrets.Secrets

	// door is what auth serves a client over its node's HTTP (door.go).
	door http.Handler

	startMu   sync.Mutex
	server    *rpc.Server
	closeOnce sync.Once
	closeErr  error
	closed    atomic.Bool

	// pollFor bounds one DevicePoll, and log is where the service writes: the
	// package's when unset.
	pollFor time.Duration
	log     *logging.ZapEventLogger
}

// New is auth, unstarted: Start builds it from its node.
func New() *Service { return &Service{} }

// clock is the service's clock as the orgs read it.
type clock struct{ s *Service }

func (c clock) Now() time.Time { return c.s.now() }

// callers is who an orgs request comes from: the user its tau token names.
type callers struct{ s *Service }

func (c callers) Caller(ctx context.Context, h http.Header) (string, error) {
	p, err := c.s.caller(ctx, h)
	if err != nil {
		return "", err
	}
	return p.user.ID, nil
}

// Projects is the project table auth keeps, nil until it starts.
func (s *Service) Projects() projects.Projects {
	if s.projects == nil {
		return nil
	}
	return s.projects
}

// Orgs is the orgs database this node serves, nil until it starts.
func (s *Service) Orgs() *orgs.Server { return s.orgServer }

// serve listens and serves. Calling it twice, or after Close, is an error.
func (s *Service) serve(ctx context.Context) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()

	if s.closed.Load() {
		return errors.New("auth: closed")
	}
	if s.server != nil {
		return errors.New("auth: already started")
	}

	server, err := rpc.Listen(ctx, s.host, Protocol, s.mount())
	if err != nil {
		return fmt.Errorf("auth: listen on %s: %w", Protocol, err)
	}
	s.server = server
	return nil
}

// Close is idempotent and stops serving.
func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		if s.stopGenesis != nil {
			s.stopGenesis()
		}
		s.startMu.Lock()
		if s.server != nil {
			s.closeErr = s.server.Close()
		}
		s.startMu.Unlock()
		if s.secrets != nil {
			s.closeErr = errors.Join(s.closeErr, s.secrets.Close())
		}
		if s.db != nil {
			s.closeErr = errors.Join(s.closeErr, s.db.Close())
		}
		s.closeErr = errors.Join(s.closeErr, s.named.Close())
		if s.region != nil {
			s.closeErr = errors.Join(s.closeErr, s.region.Close())
		}
	})
	return s.closeErr
}
