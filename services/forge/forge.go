// Package forge is all about git hosts (D55), stateless, on public HTTP at
// forge.tau.<cloud>. It takes their webhooks, verified with each link's hook
// secret and handed to plm over p2p as one push event (plm reads no hook secret,
// D72); it proves a link once the link's hook signed a delivery and its deploy key
// read the repository (D90); it follows the event feeds of hosts with no webhooks;
// and it reads each proven link's heads now and then for the pushes nothing
// delivered. It keeps nothing.
package forge

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/clients/git/drivers"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/forge/v1/forgev1connect"
	"github.com/taubyte/tau/pkg/rendezvous"
	auth "github.com/taubyte/tau/services/auth/client"
	cm "github.com/taubyte/tau/services/cm/client"
	placements "github.com/taubyte/tau/services/placement/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
)

// Protocol is "/tau/forge/v1", derived from the schema: what discovery finds
// forge's nodes by.
var Protocol = rpc.Protocol(forgev1connect.ForgeServiceName)

// Descriptor is forge's: public, and, like plm, run only where a node names it.
var Descriptor = service.Descriptor{Name: service.Forge, Protocol: Protocol, Public: true, OnlyNamed: true}

// server is forge as an instance runs it: its door, and what New and Start opened
// for it, closed with it.
type server struct {
	h      service.Host
	door   *door
	public http.Handler
	listen *rpc.Server
	named  *cm.Named
	also   []io.Closer
}

var _ service.Public = (*server)(nil)

func (s *server) Descriptor() service.Descriptor { return Descriptor }

// New makes forge on its node: the git hosts from the cloud's forges, the links from
// auth and plm's queue, both wherever discovery finds them. Nothing waits on them:
// a delivery that needs one out of reach answers 503, and the git host redelivers.
func New(h service.Host) (service.Service, error) {
	var cfg Config
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	forges, err := drivers.Registry(cfg.Forges)
	if err != nil {
		return nil, err
	}
	pinned, err := drivers.HostKeys(cfg.Forges)
	if err != nil {
		return nil, err
	}

	s := &server{h: h}
	p, also := reach(h)
	s.also = also
	hosts := registry{forges}
	p.deliveries = hosts
	p.reader = keyReader{forges: forges, pinned: pinned}
	p.clock = h
	p.log = logging.Logger("tau.forge")
	// A git host with no signed webhook reports pushes on its own feed (Gerrit's
	// stream-events), followed as a second source (streams.go).
	if len(forges.EventHosts()) > 0 {
		p.streams = hosts
	}
	s.door = newDoor(cfg, p)
	s.public = s.door.router
	return s, nil
}

// reach is what forge asks the rest of the cloud, each found by discovery: auth's
// links and the hooks kept with them, plm's queue, and the other forge nodes; and
// what closes with forge.
func reach(h service.Host) (parts, []io.Closer) {
	queue := plmclient.New(h.Peer()).Builds()
	links := auth.New(h.Peer()).Links()
	also := []io.Closer{queue, links}
	return parts{hooks: linkedHooks{links}, links: links, queue: queue, network: discovered{h}}, also
}

// Start takes its certificate from cm, listens, reads the links' heads and follows
// the git hosts' feeds.
func (s *server) Start(ctx context.Context) error {
	if s.listen != nil {
		return errors.New("forge: already started")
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
	door := placements.New(s.h.Peer()).Door(Descriptor.Name, s.public)
	s.public = door
	s.also = append(s.also, door)
	mux := http.NewServeMux()
	mux.Handle(forgev1connect.NewForgeServiceHandler(forgev1connect.UnimplementedForgeServiceHandler{}, codec.Option()))
	if s.listen, err = rpc.Listen(ctx, s.h.Peer().Host(), Protocol, mux); err != nil {
		return err
	}
	s.door.run(context.WithoutCancel(ctx))
	s.h.Serve(Protocol, s)
	return nil
}

// Close stops the feeds and the listener, then what Start opened for them.
func (s *server) Close() error {
	if s.door != nil {
		s.door.stop()
	}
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

// discovered is the forge nodes discovery finds, and this one.
type discovered struct{ h service.Host }

func (f discovered) Self() string { return f.h.Peer().ID().String() }

func (f discovered) Peers() []rendezvous.Peer {
	out := []rendezvous.Peer{{ID: f.Self(), Accepts: true}}
	for _, id := range service.Serving(f.h.Peer(), Protocol) {
		out = append(out, rendezvous.Peer{ID: id.String(), Accepts: true})
	}
	return out
}

// Public is forge's routes, which the node's HTTP serves at forge.tau.<cloud>.
func (s *server) Public() http.Handler { return s.public }

// Certificate is what a handshake for forge.tau.<cloud> is answered with.
func (s *server) Certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.named.Certificate(hello)
}
