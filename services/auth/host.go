package auth

import (
	"context"
	"fmt"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/forge/drivers"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/auth/oidc"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/auth/projects"
	"github.com/taubyte/tau/services/secrets"
)

// hostConfig is what auth reads off its node: its own keys and the forges the cloud
// serves.
type hostConfig struct {
	Auth   Config          `yaml:"auth,omitempty"`
	Forges []drivers.Forge `yaml:"forges,omitempty"`
}

// Start runs auth on its node: its users in the database the node shares under its
// name, its orgs in its own musql database under the node's root, its keys and
// OAuth secrets in the cloud's vault, the forges the cloud serves, and whoever the
// node says decides admission, when it says. A Start that fails releases what it
// opened.
func (s *Service) Start(ctx context.Context, h service.Host) (err error) {
	defer func() {
		if err != nil {
			s.Close()
		}
	}()
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return err
	}
	if cfg.Auth.Issuer == "" {
		cfg.Auth.Issuer = "tau:" + h.Cloud()
	}
	if err := cfg.Auth.defaults(); err != nil {
		return err
	}
	dbs, ok := service.Get[service.Databases](h)
	if !ok {
		return fmt.Errorf("auth: its node shares no databases")
	}
	db, err := dbs.Database(Descriptor.Name)
	if err != nil {
		return err
	}
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return fmt.Errorf("auth: its node opens no raft groups")
	}
	registry, err := drivers.Registry(cfg.Forges)
	if err != nil {
		return err
	}
	for _, f := range cfg.Auth.Forges {
		if _, err := registry.Driver(f.Host); err != nil {
			return fmt.Errorf("auth: forge app for %s: %w", f.Host, err)
		}
	}
	vault := secrets.VaultOn(h)
	s.vaultClient = vault

	s.host, s.cfg, s.store, s.vault, s.forges = h.Peer().Host(), cfg.Auth, &store{db: db}, vault.Cloud(VaultService), registry
	s.now, s.http = h.Now, oidc.Client(nil)
	s.providers, s.hashing = map[string]*oidc.Provider{}, make(chan struct{}, 2)
	s.projects = projects.New(projects.Over(db), s.now)
	s.keys = newKeyring(s.vault, *s.store, s.host.ID().String(), func() int64 { return s.now().UnixNano() })
	s.identity = &Users{s: s}
	if identity, ok := service.Get[Identity](h); ok {
		s.identity = identity
	}
	s.sync = newMusqlSync(s.host, h)
	if s.orgsDB, err = openDB(ctx, h.Root(), OrgsDatabase, groups, s.sync); err != nil {
		return err
	}
	s.orgs = orgs.New(s.orgsDB.db, clock{s})
	s.orgServer = orgs.NewServer(s.orgs, callers{s}, s.orgsDB.group, s.host, Protocol)
	if err := s.serve(ctx); err != nil {
		return err
	}
	h.Serve(Protocol, s)
	return nil
}
