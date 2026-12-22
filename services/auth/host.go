package auth

import (
	"context"
	"fmt"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/clients/git/drivers"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/auth/oidc"
	"github.com/taubyte/tau/services/auth/orgs"
	cm "github.com/taubyte/tau/services/cm/client"
	keyring "github.com/taubyte/tau/services/keyring/client"
	placements "github.com/taubyte/tau/services/placement/client"
)

// hostConfig is what auth reads off its node: its configuration and the forges
// the cloud serves.
type hostConfig struct {
	Auth   Config          `yaml:"auth,omitempty"`
	Forges []drivers.Forge `yaml:"forges,omitempty"`
}

// New makes auth on its node from its section, refusing an app for a forge the
// cloud does not serve.
func New(h service.Host) (*Service, error) {
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	if cfg.Auth.Issuer == "" {
		cfg.Auth.Issuer = "tau:" + h.Cloud()
	}
	if err := cfg.Auth.defaults(); err != nil {
		return nil, err
	}
	registry, err := drivers.Registry(cfg.Forges)
	if err != nil {
		return nil, err
	}
	for _, f := range cfg.Auth.Forges {
		if _, err := registry.Driver(f.Host); err != nil {
			return nil, fmt.Errorf("auth: forge app for %s: %w", f.Host, err)
		}
	}
	return &Service{h: h, cfg: cfg.Auth, forges: registry}, nil
}

// Start runs auth on its node: its accounts and orgs in its own musql database
// under the node's root, the old project table in the database the node shares
// under its name, beside the table its keys, an operator's secrets and the links'
// credentials, sealed under keys the keyring holds, and whoever the node says
// decides admission, when it says. On the boot its node finds a genesis.yaml, it
// keeps the secrets the file carries for it. A Start that fails releases what it
// opened.
func (s *Service) Descriptor() service.Descriptor { return Descriptor }

func (s *Service) Start(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	h := s.h
	dbs, ok := service.Get[service.Databases](h)
	if !ok {
		return fmt.Errorf("auth: its node shares no databases")
	}
	s.region = cm.New(h.Peer()).Settings()
	db, err := dbs.Database(Descriptor.Name, cm.Retention{Source: s.region, Service: Descriptor.Name})
	if err != nil {
		return err
	}
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return fmt.Errorf("auth: its node opens no raft groups")
	}
	if s.secrets, err = keyring.New(h.Peer()).Secrets(newSealed(db), Descriptor.Name, keyring.WithGenesisFallback()); err != nil {
		return err
	}

	s.host = h.Peer().Host()
	s.now, s.http = h.Now, oidc.Client(nil)
	s.providers, s.hashing = map[string]*oidc.Provider{}, make(chan struct{}, 2)
	s.keys = newCloudKeys(s.secrets, s.cfg.Issuer)
	if f, ok := service.Get[*genesis.File](h); ok {
		sealing, stop := context.WithCancel(ctx)
		s.stopGenesis = stop
		s.keys.keepGenesis(sealing, f, rpc.RetryOf(h.Peer()))
	}
	s.identity = &Users{s: s}
	if identity, ok := service.Get[Identity](h); ok {
		s.identity = identity
	}
	if s.db, err = openDB(ctx, h.Root(), groups, h.Peer()); err != nil {
		return err
	}
	s.tables = s.db.tables
	s.orgs = orgs.New(s.tables, clock{s}, links{s.secrets})
	s.orgServer = orgs.NewServer(s.orgs, callers{s}, s.leading())
	if err := s.serve(ctx); err != nil {
		return err
	}
	var at cm.HostConfig
	if err := h.Config(&at); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if s.named, err = cm.New(h.Peer()).Named(at, h.Cloud()); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	// ITS NAME IS ANSWERED BY PLACEMENT, from the nodes reporting this door.
	s.reports = placements.New(h.Peer()).Door(Descriptor.Name, s.public())
	s.door = s.reports
	h.Serve(Protocol, s)
	return nil
}
