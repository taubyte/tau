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
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/forge/v1/forgev1connect"
	"github.com/taubyte/tau/pkg/rendezvous"
	authService "github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/forge/client/drivers"
	"github.com/taubyte/tau/services/plm/clients"
	"github.com/taubyte/tau/services/plm/descriptor"
)

// Protocol is "/tau/forge/v1", derived from the schema: what discovery finds
// forge's nodes by, which dns names forge.tau.<cloud> after.
var Protocol = rpc.Protocol(forgev1connect.ForgeServiceName)

// Descriptor is forge's: public, and, like plm, run only where a node names it.
var Descriptor = service.Descriptor{Name: service.Forge, Protocol: Protocol, Public: true, OnlyNamed: true}

// maxConnections bounds the streams forge keeps to plm nodes; one push is one
// call.
const maxConnections = 4

// server is forge as an instance runs it: its door, and what New and Start opened
// for it, closed with it.
type server struct {
	h      service.Host
	door   *door
	listen *rpc.Server
	named  *cm.Named
	also   []io.Closer
}

var _ service.Public = (*server)(nil)

type closer func()

func (c closer) Close() error { c(); return nil }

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
	p, also, err := reach(h)
	s.also = also
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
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
	return s, nil
}

// reach is what forge asks the rest of the cloud, each found by discovery: auth's
// links and the hooks kept with them, plm's queue, and the other forge nodes; and
// what closes with forge.
func reach(h service.Host) (parts, []io.Closer, error) {
	pool, err := clients.NewPool(h.Peer().Host(), clients.Discovered(h, descriptor.Protocol), descriptor.Protocol, maxConnections)
	if err != nil {
		return parts{}, nil, err
	}
	also := []io.Closer{closer(pool.Close)}
	queue, err := clients.Builds(pool)
	if err != nil {
		return parts{}, also, err
	}
	links := authService.LinksOn(h)
	also = append(also, links)
	return parts{hooks: linkedHooks{links}, links: links, queue: queue, network: discovered{h}}, also, nil
}

// Start takes its certificate from cm, listens, reads the links' heads and follows
// the git hosts' feeds.
func (s *server) Start(ctx context.Context) error {
	if s.listen != nil {
		return errors.New("forge: already started")
	}
	var err error
	if s.named, err = cm.NamedOn(s.h); err != nil {
		return err
	}
	s.also = append(s.also, s.named)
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
	for _, id := range service.Serving(f.h, Protocol) {
		out = append(out, rendezvous.Peer{ID: id.String(), Accepts: true})
	}
	return out
}

// Public is forge's routes, which the node's HTTP serves at forge.tau.<cloud>.
func (s *server) Public() http.Handler { return s.door.router }

// Certificate is what a handshake for forge.tau.<cloud> is answered with.
func (s *server) Certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.named.Certificate(hello)
}
