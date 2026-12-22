// Package control is the cloud's HTTP face, at control.tau.<cloud>, for what a user
// changes in the services that keep sensitive things: a project's secrets in the
// vault, what its environments run in manifests, and the claims proving a custom
// domain is its own in cm. Each call carries the tau token auth issued; control
// checks the caller's role on the project and forwards the call over p2p to the
// service that owns it. It keeps nothing, so any number of nodes run it.
package control

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/control/v1/controlv1connect"
	auth "github.com/taubyte/tau/services/auth/client"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	vault "github.com/taubyte/tau/services/vault/client"
)

// Protocol is "/tau/control/v1", derived from the schema: what discovery finds
// control's nodes by.
var Protocol = rpc.Protocol(controlv1connect.ControlServiceName)

// Descriptor is control's: public, on every node that runs everything.
var Descriptor = service.Descriptor{Name: service.Control, Protocol: Protocol, Public: true}

var log = logging.Logger("tau.control")

// server is control as an instance runs it: its door, and what New and Start
// opened for it, closed with it.
type server struct {
	h      service.Host
	door   http.Handler
	listen *rpc.Server
	named  *cm.Named
	also   []io.Closer
}

var _ service.Public = (*server)(nil)

func (s *server) Descriptor() service.Descriptor { return Descriptor }

// New makes control on its node, asking auth, the vault, manifests and cm wherever
// discovery finds them. Nothing waits on them: a call that needs one out of reach
// is refused as unavailable.
func New(h service.Host) (service.Service, error) {
	var cfg Config
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	r, also := reach(h)
	return &server{h: h, door: newDoor(cfg, r, h).handler(), also: also}, nil
}

// reached is what control forwards to.
type reached struct {
	callers   *auth.Identities
	roles     *auth.Links
	secrets   *vault.Client
	table     *manifests.Reached
	domains   *cm.Domains
	generated *cm.Generated
	srv       *cm.Srv
	kept      *cm.Kept
}

func reach(h service.Host) (reached, []io.Closer) {
	authority := auth.New(h.Peer())
	certs := cm.New(h.Peer())
	r := reached{
		callers:   authority.Identities(),
		roles:     authority.Links(),
		secrets:   vault.New(h.Peer()),
		table:     manifests.New(h.Peer()).Table(),
		domains:   certs.Domains(),
		generated: certs.Generated(),
		srv:       certs.Srv(),
		kept:      certs.Kept(),
	}
	return r, []io.Closer{r.callers, r.roles, r.secrets, r.table, r.domains, r.generated, r.srv, r.kept}
}

// Start takes its certificate from cm and listens, so discovery finds it.
func (s *server) Start(ctx context.Context) error {
	if s.listen != nil {
		return errors.New("control: already started")
	}
	var at cm.HostConfig
	if err := s.h.Config(&at); err != nil {
		return err
	}
	var err error
	if s.named, err = cm.New(s.h.Peer()).Named(at, s.h.Cloud()); err != nil {
		return err
	}
	s.also = append(s.also, s.named)
	// ITS NAME IS ANSWERED BY PLACEMENT, from the nodes reporting this door.
	door := placements.New(s.h.Peer()).Door(Descriptor.Name, s.door)
	s.door = door
	s.also = append(s.also, door)
	mux := http.NewServeMux()
	mux.Handle(controlv1connect.NewControlServiceHandler(controlv1connect.UnimplementedControlServiceHandler{}, codec.Option()))
	if s.listen, err = rpc.Listen(ctx, s.h.Peer().Host(), Protocol, mux); err != nil {
		return err
	}
	s.h.Serve(Protocol, s)
	return nil
}

// Close stops the listener, then what New and Start opened for it.
func (s *server) Close() error {
	var errs []error
	if s.listen != nil {
		errs = append(errs, s.listen.Close())
	}
	for i := len(s.also) - 1; i >= 0; i-- {
		errs = append(errs, s.also[i].Close())
	}
	s.also = nil
	return errors.Join(errs...)
}

// Public is control's routes, which the node's HTTP serves at control.tau.<cloud>.
func (s *server) Public() http.Handler { return s.door }

// Certificate is what a handshake for control.tau.<cloud> is answered with.
func (s *server) Certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.named.Certificate(hello)
}
