// Package proxy serves the vocabulary's `proxy` kind: a raw TCP connection accepted
// at the edge and carried to a workload's listening socket, for protocols a gateway
// cannot parse (Postgres, Redis, MQTT, game servers).
//
// A proxy listens on every address of the node, on a kernel-picked port that clients
// find through DNS (socket.go). It terminates TLS itself, since it is the socket
// (tls.go). `routing: router` lets a function choose the destination from the
// source address and leading bytes (route.go); `transformers:` pass the bytes
// through functions in both directions (shape.go). Both run on a worker.
//
// A connection that cannot be served is closed with nothing written, since a raw
// socket has no status line; the reason goes to the operator's log. Rate-limit
// refusals are not logged (limits.go).
package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/invoke"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/ratelimit"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/splice"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// Workers opens a connection to a workload, wherever it runs. The proxy does not
// choose a node: that is a routing decision made from live measurements.
type Workers interface {
	Conn(ctx context.Context, at specs.Address, port string) (net.Conn, error)

	// Direct asks a proxy router where one connection goes, and Authorize asks an
	// authorizer whether it is carried at all. Both are placed as the workload is.
	Direct(ctx context.Context, at specs.Address, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error)
	Authorize(ctx context.Context, at specs.Address, conn *invoke.Connection) (*invoke.Verdict, error)
}

// Projects reads a deployment's compiled project.
type Projects interface {
	At(ctx context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error)
}

// Srvs reads the SRV id cm gave a proxy of a deployment when it was deployed.
// services/cm's Srv is one.
type Srvs interface {
	Get(ctx context.Context, r *cmv1.ResourceRef) (*cmv1.SrvName, error)
}

// Certificates serves a project's certificates: one cm orders for the names it
// declares, or one uploaded to it. services/cm's Certificates is one.
type Certificates interface {
	ForCertificate(ctx context.Context, d cm.Declared) (tls.Certificate, error)
}

// Bind is one socket and the proxy resource it serves. At L4 there is no Host header
// to demultiplex on, so one listener serves exactly one proxy.
type Bind struct {
	Project     string
	Environment string
	Name        string

	// Scope is the namespace chain holding the proxy, outermost first.
	Scope []string
}

// Key tells two proxies apart across deployments and namespaces: the four fields
// joined, none of which may hold a "/".
func (b Bind) Key() string {
	parts := make([]string, 0, len(b.Scope)+3)
	parts = append(parts, b.Project, b.Environment)
	parts = append(parts, b.Scope...)
	return strings.Join(append(parts, b.Name), "/")
}

// Config is what an operator declared.
type Config struct {
	// ConnectTimeout bounds reaching the workload, not the connection: a psql
	// session lasts hours.
	ConnectTimeout time.Duration `yaml:"connectTimeout"`

	// Sweep is how often this node compares what it is listening for to what
	// it holds. Default DefaultSweep.
	Sweep time.Duration `yaml:"sweep"`

	// Wildcard is the certificate for this cloud's own zone, which a generated host
	// terminates TLS with. No project can hold a key for that zone.
	Wildcard Certificate `yaml:"wildcard"`

	// Peek is how many bytes a router may ask to see before deciding, and
	// Decide is how long the whole decision may take. Defaults DefaultPeek and
	// DefaultDecide. Neither is the router's to raise: a router asking for more is a
	// client holding the listener open by sending nothing.
	Peek   int           `yaml:"peek"`
	Decide time.Duration `yaml:"decide"`

	// MaxSources bounds the rate-limit table, so a spray of one connection per address
	// cannot spend this node's memory. Default DefaultMaxSources.
	MaxSources int `yaml:"maxSources"`

	// CloudFqdn is the zone this cloud serves, e.g. "tau.example.io". A generated host
	// compiles to its `<label>` and the rest is not the project's to assert.
	// With none, only names in zones the projects declare can be published. It is the
	// node's cloudfqdn, set by the instance, never a key of its own.
	CloudFqdn string `yaml:"-"`
}

// Certificate is a chain and its key, in PEM.
type Certificate = certificate.Pair

// DefaultConnectTimeout is how long reaching a workload may take.
const DefaultConnectTimeout = 10 * time.Second

// DefaultMaxSources is how many sources a proxy remembers a rate for.
const DefaultMaxSources = 4096

func (c Config) peekLimit() int {
	if c.Peek < 1 {
		return DefaultPeek
	}
	return c.Peek
}

func (c Config) decideTimeout() time.Duration {
	if c.Decide <= 0 {
		return DefaultDecide
	}
	return c.Decide
}

func (c Config) maxSources() int {
	if c.MaxSources < 1 {
		return DefaultMaxSources
	}
	return c.MaxSources
}

var (
	// ErrUnservable is a resource this cloud cannot serve as written: a
	// certificate it has no way to obtain, a forward that names nothing, a
	// router it cannot find.
	ErrUnservable = errors.New("proxy: this cloud cannot serve that proxy as declared")
)

// parts is what a proxy reaches, each built from its host by Start: the projects it
// reads proxies from, the workers it carries connections to, placement, which says
// the proxies it carries, and cm, which gives their SRV ids and holds their
// certificates.
type parts struct {
	workers   Workers
	projects  Projects
	listeners Listeners
	srvs      Srvs
	certs     Certificates
}

// Service accepts connections for proxy resources.
type Service struct {
	h       service.Host
	section hostConfig
	cfg     Config
	reach   parts

	// warn is where a refused connection says why. A raw socket has no status line,
	// so this is the only place a reason can go.
	warn func(string, ...any)

	mu     sync.Mutex
	served map[string]*bound
	closed bool
	// tunnels is every connection being carried, by the proxy it came through.
	tunnels map[string]*carrying

	// handling is how many connections it is carrying now, for placement.
	handling atomic.Int64

	// refusals is the last reason each proxy could not be served, so a sweep does not
	// repeat it every ten seconds.
	refusals map[string]string

	// buckets is how fast connections may arrive, per proxy per source; open
	// is how many may be held at once.
	buckets *ratelimit.Buckets
	open    *ratelimit.Gauge

	// told asks the sweep Start runs to sweep now.
	told told

	// stop ends the sweep Start runs, and done is closed once it has; owned is what
	// Start opened for it. All closed with it.
	stop      context.CancelFunc
	done      chan struct{}
	owned     []io.Closer
	closeOnce sync.Once
}

// bound is one proxy this node is currently accepting connections for.
type bound struct {
	listener net.Listener
	socket   Socket
	binding  binding

	// limits is what one source may open on it. It is held here because it is consulted
	// before the project is read; the sweep refreshes it.
	limits limits

	// upgrade is how a starttls proxy's connections ask for TLS; nil for every other.
	upgrade *upgrade
}

// binding is what a listener is bound with, which a change to drains it: the name
// and protocol clients look it up by, and how it answers TLS. None for a listener
// its caller handed in.
type binding struct {
	host, protocol string
	tls            specs.ProxyTls
}

func bindingOf(sock Socket, r specs.Resource) binding {
	return binding{host: sock.Host, protocol: sock.Protocol, tls: specs.ReadProxy(r).Tls}
}

// Serving is every proxy this node accepts connections for: what DNS needs, the
// SRV id and the name a client looks up, and the port the kernel gave it.
func (s *Service) Serving() []Socket {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]Socket, 0, len(s.served))
	for _, b := range s.served {
		if b.socket.ID != "" || b.socket.Host != "" {
			out = append(out, b.socket)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Host < out[j].Host
	})
	return out
}

// New makes the proxy on its node from its section.
func New(h service.Host) (*Service, error) {
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	cfg.Config.CloudFqdn = cfg.CloudFqdn
	return &Service{h: h, section: cfg, warn: log.Warnf, told: make(told, 1)}, nil
}

func (s *Service) assemble(cfg Config, p parts) {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = DefaultConnectTimeout
	}
	s.cfg, s.reach = cfg, p
	s.served, s.refusals, s.tunnels = map[string]*bound{}, map[string]string{}, map[string]*carrying{}
	s.buckets, s.open = ratelimit.NewBuckets(nil, cfg.maxSources()), ratelimit.NewGauge()
}

// Serve binds this proxy and carries every connection on it. It answers where it
// landed, which DNS publishes as an SRV record at the proxy's SRV id. One whose id
// cannot be read holds no port: nothing could find it.
func (s *Service) Serve(ctx context.Context, b Bind) (Socket, error) {
	proj, hosts, r, id, err := s.resource(ctx, b)
	if err != nil {
		return Socket{}, err
	}
	srv, err := s.reach.srvs.Get(ctx, &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: b.Project, Environment: b.Environment}, Resource: id})
	if err != nil {
		return Socket{}, fmt.Errorf("proxy: %s's SRV id: %w", b.Name, err)
	}
	l, sock, err := s.listen(proj, hosts, r, id, b.Name)
	if err != nil {
		return Socket{}, err
	}
	sock.ID = srv.GetId()

	// The certificate is resolved after the bind and before anything is accepted, so a
	// proxy that asked for TLS and cannot have it holds no port.
	cfg, err := s.certificateFor(b.Project, proj, hosts, r, id)
	if err != nil {
		l.Close()
		return Socket{}, err
	}
	held := bound{socket: sock, binding: bindingOf(sock, r), limits: limitsOf(r)}
	if cfg != nil {
		if held.upgrade, err = upgradeOf(r, b.Name, cfg, sock.Host); err != nil {
			l.Close()
			return Socket{}, err
		}
		if held.upgrade == nil {
			l = tls.NewListener(l, cfg)
		}
	}

	if err := s.accept(ctx, l, held, b); err != nil {
		return Socket{}, err
	}
	return sock, nil
}

// resource reads this proxy out of its deployment, with the names the deployment
// was published with.
func (s *Service) resource(ctx context.Context, b Bind) (*specs.Project, []string, specs.Resource, string, error) {
	proj, at, err := s.reach.projects.At(ctx, manifests.Deployment{Project: b.Project, Environment: b.Environment})
	if err != nil {
		return nil, nil, specs.Resource{}, "", err
	}
	r, id, err := proj.Resource(b.Scope, specs.KindProxy, b.Name)
	return proj, at.Hosts, r, id, err
}

// Accept carries every connection on an already-bound listener. It is what a
// test uses, and what a composer with its own socket would.
func (s *Service) Accept(ctx context.Context, l net.Listener, b Bind) error {
	return s.accept(ctx, l, bound{}, b)
}

func (s *Service) accept(ctx context.Context, l net.Listener, held bound, b Bind) error {
	key := b.Key()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		l.Close()
		return errors.New("proxy: closed")
	}
	if other, ok := s.served[key]; ok {
		// ONE LISTENER PER RESOURCE. Two would each get half the connections
		// and only one of them would be in DNS.
		s.mu.Unlock()
		l.Close()
		return fmt.Errorf("proxy: %s is already served on %s", key, other.socket.Host)
	}
	held.listener = l
	s.served[key] = &held
	s.mu.Unlock()

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}

			// The budget is spent before the project is read, and a refusal is neither
			// written to nor logged.
			done, ok := s.admit(key, s.limitsFor(key), conn.RemoteAddr())
			if !ok {
				conn.Close()
				continue
			}

			go func() {
				s.handling.Add(1)
				defer s.handling.Add(-1)
				defer done()
				s.carry(ctx, conn, b, held.upgrade)
			}()
		}
	}()
	return nil
}

// limitsFor is what the last sweep read off this proxy.
func (s *Service) limitsFor(key string) limits {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.served[key]; ok {
		return b.limits
	}
	return limits{}
}

// carry takes one connection to wherever it goes: upgraded to TLS when it asks for
// it (starttls.go), asked about, then forwarded or routed (route.go), then carried
// both ways.
func (s *Service) carry(ctx context.Context, from net.Conn, b Bind, up *upgrade) {
	defer from.Close()

	proj, _, r, id, err := s.resource(ctx, b)
	if err != nil {
		// A raw socket has no status line, so the reason goes to the operator.
		s.warn("proxy: %s/%s: %s", b.Environment, b.Name, err)
		return
	}

	// Where the proxy itself is, not the bind: an omitted namespace means the proxy's
	// own scope.
	_, scope, _, ok := proj.Locate(id)
	if !ok {
		s.warn("proxy: %s could not be located in this project", b.Name)
		return
	}

	if up != nil {
		upgraded, err := up.of(ctx, from)
		if err != nil {
			s.warn("proxy: %s/%s: %s", b.Environment, b.Name, err)
			return
		}
		defer upgraded.Close()
		from = upgraded
	}

	conn := s.connectionOf(r, b, from)
	if err := s.authorized(ctx, r, b, scope, conn); err != nil {
		s.warn("proxy: %s/%s: %s", b.Environment, b.Name, err)
		return
	}

	var (
		at     specs.Address
		port   string
		peeked []byte
	)
	if specs.ReadProxy(r).Routing == specs.ProxyRoutingRouter {
		at, port, peeked, err = s.directed(ctx, r, b, scope, conn, from)
	} else {
		at, port, err = s.forwardedTo(r, b, scope)
	}
	if err != nil {
		s.warn("proxy: %s/%s: %s", b.Environment, b.Name, err)
		return
	}

	dial, cancel := context.WithTimeout(ctx, s.cfg.ConnectTimeout)
	defer cancel()

	to, err := s.reach.workers.Conn(dial, at, port)
	if err != nil {
		s.warn("proxy: %s/%s reaching %s/%s: %s", b.Environment, b.Name, at.Kind, at.Name, err)
		return
	}
	defer to.Close()
	if up != nil {
		if to, err = up.greeted(to); err != nil {
			s.warn("proxy: %s/%s: %s/%s: %s", b.Environment, b.Name, at.Kind, at.Name, err)
			return
		}
	}

	// What the router read is still the client's bytes.
	if len(peeked) > 0 {
		if _, err := to.Write(peeked); err != nil {
			return
		}
	}
	t := newTunnel(from, to, specs.ReadProxy(r).Lifetime)
	defer s.opened(b, t)()
	defer t.end()
	splice.Both(t.ends())
}

// connectionOf is what a router or an authorizer is told about this connection: a
// peer address, the name it arrived on, and the handshake if there was one.
func (s *Service) connectionOf(r specs.Resource, b Bind, from net.Conn) *invoke.Connection {
	// The name and the service label come off the listener, which alone knows what the
	// cloud's zone made of a generated host. Without a listener entry (Accept) the name
	// is empty and the label is the resource's own.
	conn := &invoke.Connection{Transport: Transport}
	if held, ok := s.heldSocket(b.Key()); ok {
		conn.Host, conn.Protocol = held.Host, held.Protocol
	}
	if conn.Protocol == "" {
		conn.Protocol = protocolOf(r, b.Name)
	}
	if addr := from.RemoteAddr(); addr != nil {
		conn.Source = addr.String()
	}
	if tlsConn, ok := from.(*tls.Conn); ok {
		// Completing the handshake here exposes the requested name to a router without it
		// parsing a ClientHello.
		if err := tlsConn.HandshakeContext(context.Background()); err == nil {
			conn.ServerName = tlsConn.ConnectionState().ServerName
		}
	}
	return conn
}

// protocolOf is the service r speaks: the one it names, else its own name.
func protocolOf(r specs.Resource, name string) string {
	declared := specs.ReadProxy(r)
	if declared.Service != "" {
		return declared.Service
	}
	if declared.Name != "" {
		return declared.Name
	}
	return name
}

// heldSocket is where this proxy ended up listening, for whoever needs the name
// it answers on.
func (s *Service) heldSocket(key string) (Socket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.served[key]; ok {
		return b.socket, true
	}
	return Socket{}, false
}

// forwardedTo is the workload a `routing: forward` proxy streams to.
func (s *Service) forwardedTo(r specs.Resource, b Bind, scope []string) (specs.Address, string, error) {
	forward := specs.ReadProxy(r).Forward
	kind, path := forward.Kind, forward.Name
	if kind == "" || path == "" {
		return specs.Address{}, "", fmt.Errorf("%w: it forwards to nothing", ErrUnservable)
	}

	at, name := specs.RefPath(scope, path)
	return specs.Address{
		Project:     b.Project,
		Environment: b.Environment,
		Scope:       at,
		Kind:        kind,
		Name:        name,
	}, forward.Port, nil
}

// Close stops accepting. Connections already open are left alone: a proxy that
// cut live sessions to reload would be worse than one that stops taking new
// ones.
func (s *Service) Close() error {
	if s.stop != nil {
		s.stop()
		<-s.done
	}
	s.mu.Lock()
	s.closed = true
	for _, b := range s.served {
		b.listener.Close()
	}
	clear(s.served)
	clear(s.refusals)
	s.mu.Unlock()

	var errs []error
	s.closeOnce.Do(func() {
		for _, c := range s.owned {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	})
	return errors.Join(errs...)
}
