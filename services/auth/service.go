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
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	logging "github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/forge"
	"github.com/taubyte/tau/services/auth/oidc"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/auth/projects"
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

	identity Identity

	cfg    Config
	store  *store
	keys   *keyring
	forges *forge.Registry
	vault  Vault
	http   *http.Client
	now    func() time.Time
	// hashing bounds concurrent Argon2 work: each is 64 MiB.
	hashing chan struct{}

	// projects is the project table, kept in the users' store.
	projects *projects.Table

	// sync is how auth's databases reach their copies on the other auth nodes.
	// orgsDB is the orgs database (D95), orgs what it holds, and orgServer what
	// serves it, sending a write to the auth node leading it.
	sync      *musqlSync
	orgsDB    *authDB
	orgs      *orgs.Orgs
	orgServer *orgs.Server

	oidcMu    sync.Mutex
	providers map[string]*oidc.Provider

	// vaultClient is the vault Start reached, closed with the service.
	vaultClient io.Closer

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
		s.startMu.Lock()
		if s.server != nil {
			s.closeErr = s.server.Close()
		}
		s.startMu.Unlock()
		if s.vaultClient != nil {
			s.vaultClient.Close()
		}
		if s.orgsDB != nil {
			s.closeErr = errors.Join(s.closeErr, s.orgsDB.Close())
		}
	})
	return s.closeErr
}
