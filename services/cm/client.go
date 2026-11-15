package cm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
)

// client.go is how a node gets the certificates its public listener serves: from cm
// (D46). It asks a cm node for a name's certificate and key and caches them until
// that node says the name has a newer one (pkg/protocolcache); cm renews one that
// is due behind it. The cm beside it, when it runs one, is asked directly. HTTP-01
// is answered from the cloud's account thumbprint, which cm gives it. It is the one
// helper every public listener takes its certificates from: GetCertificate is a
// tls.Config's.

// ErrNoMembers is a cloud where no node reports this service.
var ErrNoMembers = errors.New("cm: no cm node is reachable")

// Client reads the cloud's certificates from cm and caches them.
type Client struct {
	host    host.Host
	locate  Locator
	cfg     CertificateConfig
	timeout time.Duration
	logf    func(string, ...any)

	w     *protocolcache.Watcher[*cmNode]
	certs *protocolcache.Cache[*cmNode, certRead, *tls.Certificate]

	mu    sync.Mutex
	conns map[peer.ID]*rpc.Client
	// local is each name's certificate as the store beside this client last handed
	// it, parsed once per issuance.
	local      map[string]*parsed
	thumbprint string

	ctx    context.Context
	cancel context.CancelFunc

	// also is what ClientOn opened for the client, closed with it.
	also []io.Closer
}

// parsed is a certificate parsed, and the issuance it is.
type parsed struct {
	cert     *tls.Certificate
	issuance string
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithLogger is where what no caller waits on is said.
func WithLogger(logf func(string, ...any)) ClientOption {
	return func(c *Client) { c.logf = logf }
}

// NewClient builds a client over the cm at finds, asked at call time.
func NewClient(h host.Host, at Locator, whole Config, opts ...ClientOption) (*Client, error) {
	if h == nil {
		return nil, ErrNoHost
	}
	cfg, err := whole.Certificate.normalised()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{
		host: h, locate: at, cfg: cfg,
		timeout: 30 * time.Second,
		logf:    func(string, ...any) {},
		conns:   map[peer.ID]*rpc.Client{},
		local:   map[string]*parsed{},
		ctx:     ctx, cancel: cancel,
	}
	for _, opt := range opts {
		opt(c)
	}
	c.w = protocolcache.NewWatcher[*cmNode](members{c}, protocolcache.DefaultWatcherLimits)
	c.certs = protocolcache.NewCache[*cmNode, certRead, *tls.Certificate](c.w, protocolcache.DefaultCacheLimits, nil)
	return c, nil
}

// Close ends every session and stream.
// Held is every name this client holds a certificate for, sorted: what a gateway
// tells placement, which dns answers a name with first.
func (c *Client) Held() []string {
	seen := map[string]bool{}
	for _, r := range c.certs.Held() {
		seen[r.name] = true
	}
	c.mu.Lock()
	for name := range c.local {
		seen[name] = true
	}
	c.mu.Unlock()
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (c *Client) Close() error {
	c.cancel()
	c.w.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, conn := range c.conns {
		conn.Close()
		delete(c.conns, id)
	}
	clear(c.local)
	var errs []error
	for _, also := range c.also {
		errs = append(errs, also.Close())
	}
	c.also = nil
	return errors.Join(errs...)
}

// members is where a client finds the cm nodes it caches certificates through: those
// its locator names, other than its own.
type members struct{ c *Client }

func (m members) Found() ([]peer.ID, error) {
	var out []peer.ID
	for _, p := range m.c.locate.Members() {
		if p != m.c.host.ID() {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, ErrNoMembers
	}
	return out, nil
}

func (m members) Dial(p peer.ID) (*cmNode, error) {
	conn, err := rpc.NewClient(m.c.host, p, Protocol)
	if err != nil {
		return nil, err
	}
	return &cmNode{conn: conn, svc: cmv1connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

// cmNode is one cm node a client caches certificates through.
type cmNode struct {
	conn *rpc.Client
	svc  cmv1connect.CertificateServiceClient
}

func (n *cmNode) Watch(ctx context.Context) (protocolcache.Stream, error) {
	return n.svc.Watch(ctx, connect.NewRequest(&protocolcachev1.WatchRequest{}))
}

func (n *cmNode) Forget(ctx context.Context, session string, entries []uint64) error {
	_, err := n.svc.Forget(ctx, connect.NewRequest(&protocolcachev1.ForgetRequest{Session: session, Entries: entries}))
	return err
}

func (n *cmNode) Close() error {
	n.conn.Close()
	return nil
}

// certRead is one certificate a client caches: a name, and the project and zone it
// is proven for when it is outside the cloud's zone.
type certRead struct{ name, project, zone string }

func (r certRead) From(ctx context.Context, n *cmNode, b protocolcache.Bind) (*tls.Certificate, bool, error) {
	req := connect.NewRequest(&cmv1.ObtainRequest{Name: r.name, Project: r.project, Zone: r.zone})
	b.On(req.Header())
	res, err := n.svc.Obtain(ctx, req)
	if err != nil {
		return nil, false, unwire(err)
	}
	cert, err := keyPair(res.Msg)
	if err != nil {
		return nil, false, err
	}
	return cert, protocolcache.WasBound(res.Header(), nil), nil
}

// keyPair is an Obtained certificate as a listener serves it.
func keyPair(o *cmv1.Obtained) (*tls.Certificate, error) {
	key := o.GetKey()
	cert, err := pkgcertificate.KeyPair(append(append([]byte(nil), o.GetChain()...), key...))
	clear(key)
	if err != nil {
		return nil, err
	}
	if cert.Leaf == nil {
		if cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0]); err != nil {
			return nil, err
		}
	}
	return &cert, nil
}

// targets is every cm node, this one first when it runs one.
func (c *Client) targets() []peer.ID {
	var all []peer.ID
	if c.locate.Store() != nil {
		all = append(all, c.host.ID())
	}
	for _, p := range c.locate.Members() {
		if !slices.Contains(all, p) && p != c.host.ID() {
			all = append(all, p)
		}
	}
	return all
}

// unary is the part of cm's certificates a client calls without a stream: the
// generated client, or the handler of the store beside it.
type unary interface {
	Obtain(context.Context, *connect.Request[cmv1.ObtainRequest]) (*connect.Response[cmv1.Obtained], error)
	Thumbprint(context.Context, *connect.Request[cmv1.Empty]) (*connect.Response[cmv1.AccountThumbprint], error)
}

func (c *Client) at(p peer.ID) (unary, error) {
	if p == c.host.ID() {
		if s := c.locate.Store(); s != nil {
			return handler{s}, nil
		}
	}
	conn, err := c.conn(p)
	if err != nil {
		return nil, err
	}
	return cmv1connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
}

func (c *Client) conn(p peer.ID) (*rpc.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conn, ok := c.conns[p]; ok {
		return conn, nil
	}
	conn, err := rpc.NewClient(c.host, p, Protocol)
	if err != nil {
		return nil, err
	}
	c.conns[p] = conn
	return conn, nil
}

// first calls fn on cm's nodes in turn until one answers; an answer about the request
// is the answer.
func (c *Client) first(fn func(api unary) error) error {
	targets := c.targets()
	if len(targets) == 0 {
		return ErrNoMembers
	}
	var failures []error
	for _, p := range targets {
		api, err := c.at(p)
		if err == nil {
			err = fn(api)
		}
		switch connect.CodeOf(err) {
		case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeNotFound, connect.CodeUnimplemented:
			return unwire(err)
		}
		if err == nil {
			return nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", p, err))
	}
	return errors.Join(failures...)
}

// unwire is a cm node's refusal as this package's sentinel, so a caller tells a name
// outside its zone, an unproven domain and a cloud issuing nothing apart.
func unwire(err error) error {
	var refused *connect.Error
	if !errors.As(err, &refused) {
		return err
	}
	switch refused.Code() {
	case connect.CodeInvalidArgument:
		return fmt.Errorf("%w: %s", ErrNotZone, refused.Message())
	case connect.CodeFailedPrecondition:
		return fmt.Errorf("%w: %s", ErrUnproven, refused.Message())
	case connect.CodeUnimplemented:
		return fmt.Errorf("%w: %s", ErrDisabled, refused.Message())
	}
	return err
}

// Certificate is the certificate for name, a name in the cloud's zone.
func (c *Client) Certificate(ctx context.Context, name string) (tls.Certificate, error) {
	name = normal(name)
	if !c.cfg.inZone(name) {
		return tls.Certificate{}, fmt.Errorf("%w: %s is not in %s", ErrNotZone, name, c.cfg.Zone)
	}
	return c.certificate(ctx, certRead{name: c.cfg.served(name)})
}

// ForProject is the certificate for name in project's custom zone, ordered by cm
// only while the zone is proven to be the project's.
func (c *Client) ForProject(ctx context.Context, project, zone, name string) (tls.Certificate, error) {
	name, zone = normal(name), normal(zone)
	if c.cfg.inZone(name) {
		return c.Certificate(ctx, name)
	}
	if !under(zone, name) {
		return tls.Certificate{}, fmt.Errorf("%w: %s is not in %s", ErrNotZone, name, zone)
	}
	return c.certificate(ctx, certRead{name: name, project: project, zone: zone})
}

func (c *Client) certificate(ctx context.Context, r certRead) (tls.Certificate, error) {
	if s := c.locate.Store(); s != nil {
		return c.fromLocal(ctx, s, r)
	}
	cert, err := c.certs.Get(ctx, r)
	if err != nil {
		return tls.Certificate{}, err
	}
	return *cert, nil
}

// fromLocal is r's certificate from the store beside this client, parsed again only
// when it hands out another issuance.
func (c *Client) fromLocal(ctx context.Context, s *Store, r certRead) (tls.Certificate, error) {
	res, err := handler{s}.Obtain(ctx, connect.NewRequest(&cmv1.ObtainRequest{Name: r.name, Project: r.project, Zone: r.zone}))
	if err != nil {
		return tls.Certificate{}, unwire(err)
	}
	c.mu.Lock()
	held, ok := c.local[r.name]
	c.mu.Unlock()
	if ok && held.issuance == res.Msg.GetIssuance() {
		clear(res.Msg.GetKey())
		return *held.cert, nil
	}
	cert, err := keyPair(res.Msg)
	if err != nil {
		return tls.Certificate{}, err
	}
	c.mu.Lock()
	c.local[r.name] = &parsed{cert: cert, issuance: res.Msg.GetIssuance()}
	c.mu.Unlock()
	return *cert, nil
}

// Challenge is the HTTP-01 answer for token, from the account thumbprint cm gives.
func (c *Client) Challenge(token string) (string, bool) {
	c.mu.Lock()
	thumbprint := c.thumbprint
	c.mu.Unlock()
	if thumbprint == "" {
		ctx, cancel := context.WithTimeout(c.ctx, c.timeout)
		defer cancel()
		err := c.first(func(api unary) error {
			res, err := api.Thumbprint(ctx, connect.NewRequest(&cmv1.Empty{}))
			if err == nil {
				thumbprint = res.Msg.GetValue()
			}
			return err
		})
		if err != nil || thumbprint == "" {
			return "", false
		}
		c.mu.Lock()
		c.thumbprint = thumbprint
		c.mu.Unlock()
	}
	return acme.Answer(thumbprint, token)
}

// GetCertificate is a tls.Config's: the certificate for the handshake's name.
func (c *Client) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	name := normal(hello.ServerName)
	if name == "" {
		return nil, errors.New("cm: the handshake names no server")
	}
	ctx := hello.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cert, err := c.Certificate(ctx, name)
	if err != nil {
		return nil, err
	}
	return &cert, nil
}

// TLSConfig serves every name in the zone with what this client holds.
func (c *Client) TLSConfig() *tls.Config {
	return &tls.Config{GetCertificate: c.GetCertificate, MinVersion: tls.VersionTLS12}
}
