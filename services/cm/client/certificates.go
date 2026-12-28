package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
)

// client.go is how a node gets the certificates its public listener serves: from
// cm. It asks a cm node for a name's certificate and key, or a project
// certificate's, and caches them until that node says it has a newer one
// (pkg/protocolcache); cm renews one that
// is due behind it. The cm beside it, when it runs one, is asked directly. A CA's
// HTTP-01 request is answered with what cm holds open for its host and token, asked
// of cm every time. It is the one
// helper every public listener takes its certificates from: GetCertificate is a
// tls.Config's.

// ErrNoPeers is a cloud where no node reports this service.
var ErrNoPeers = errors.New("cm: no cm node is reachable")

// Certificates reads the cloud's certificates from cm and caches them.
type Certificates struct {
	node    taupeer.Node
	cfg     CertificateConfig
	timeout time.Duration
	logf    func(string, ...any)

	w     *protocolcache.Watcher[*cmNode]
	certs *protocolcache.Cache[*cmNode, certRead, *tls.Certificate]

	mu    sync.Mutex
	conns map[peer.ID]*rpc.Client

	// also is what Issued opened for them, closed with them.
	also []io.Closer
}

// CertificatesOption configures Certificates.
type CertificatesOption func(*Certificates)

// WithLogger is where what no caller waits on is said.
func WithLogger(logf func(string, ...any)) CertificatesOption {
	return func(c *Certificates) { c.logf = logf }
}

// Certificates is the cloud's certificates as whole says it issues them, read from
// the cm nodes discovery finds at call time.
func (c *Client) Certificates(whole Config, opts ...CertificatesOption) (*Certificates, error) {
	if c.node == nil {
		return nil, ErrNoHost
	}
	// A CLOUD THAT ORDERS NO CERTIFICATE STILL SERVES ONE UPLOADED, so the ordering
	// half is checked only when it is on.
	cfg := whole.Certificate
	if cfg.ACME.Enabled {
		var err error
		if cfg, err = cfg.Normalised(); err != nil {
			return nil, err
		}
	} else if cfg.Zone = Normal(cfg.Zone); cfg.Zone == "" {
		return nil, ErrNoZone
	}
	out := &Certificates{
		node: c.node, cfg: cfg,
		timeout: 30 * time.Second,
		logf:    func(string, ...any) {},
		conns:   map[peer.ID]*rpc.Client{},
	}
	for _, opt := range opts {
		opt(out)
	}
	out.w = protocolcache.NewWatcher[*cmNode](peers{out}, protocolcache.DefaultWatcherLimits)
	out.certs = protocolcache.NewCache[*cmNode, certRead, *tls.Certificate](out.w, protocolcache.DefaultCacheLimits, nil)
	return out, nil
}

// Close ends every session and stream.
// Held is every name this client holds a certificate for, sorted: what a gateway
// tells placement, which dns answers a name with first.
func (c *Certificates) Held() []string {
	seen := map[string]bool{}
	for _, r := range c.certs.Held() {
		if r.id == "" {
			seen[r.name] = true
		}
		for _, n := range decodeNames(r.names) {
			seen[n.Name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Sessions is how many cm nodes this client holds a live session with.
func (c *Certificates) Sessions() int { return c.w.Live() }

// Cached is how many certificates this client holds.
func (c *Certificates) Cached() int { return c.certs.Len() }

func (c *Certificates) Close() error {
	c.w.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, conn := range c.conns {
		conn.Close()
		delete(c.conns, id)
	}
	var errs []error
	for _, also := range c.also {
		errs = append(errs, also.Close())
	}
	c.also = nil
	return errors.Join(errs...)
}

// peers is where a client finds the cm nodes it caches certificates through: those
// its locator names.
type peers struct{ c *Certificates }

func (m peers) Found() ([]peer.ID, error) {
	out := found(m.c.node)
	if len(out) == 0 {
		return nil, ErrNoPeers
	}
	return out, nil
}

func (m peers) Dial(p peer.ID) (*cmNode, error) {
	conn, err := rpc.NewClient(m.c.node.Host(), p, Protocol)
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

// certRead is one certificate a client caches: a name in the cloud's zone, or a
// project's certificate for the names a deployment declares, encodeNames'.
type certRead struct {
	name        string
	project, id string
	provided    bool
	names       string
}

func (r certRead) request() *cmv1.ObtainRequest {
	if r.id == "" {
		return &cmv1.ObtainRequest{Name: r.name}
	}
	return Declared{Project: r.project, ID: r.id, Provided: r.provided, Names: decodeNames(r.names)}.Request()
}

func (r certRead) From(ctx context.Context, n *cmNode, b protocolcache.Bind) (*tls.Certificate, bool, error) {
	req := connect.NewRequest(r.request())
	b.On(req.Header())
	res, err := n.svc.Obtain(ctx, req)
	switch {
	case err == nil:
	case r.id != "" && connect.CodeOf(err) == connect.CodeInvalidArgument:
		return nil, false, fmt.Errorf("%w: %s", ErrBadCertificate, messageOf(err))
	default:
		return nil, false, Unwire(err)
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

// unary is the part of cm's certificates a client calls without a stream.
type unary interface {
	Obtain(context.Context, *connect.Request[cmv1.ObtainRequest]) (*connect.Response[cmv1.Obtained], error)
	Challenge(context.Context, *connect.Request[cmv1.ChallengeRequest]) (*connect.Response[cmv1.ChallengeAnswer], error)
}

func (c *Certificates) at(p peer.ID) (unary, error) {
	conn, err := c.conn(p)
	if err != nil {
		return nil, err
	}
	return cmv1connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
}

func (c *Certificates) conn(p peer.ID) (*rpc.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conn, ok := c.conns[p]; ok {
		return conn, nil
	}
	conn, err := rpc.NewClient(c.node.Host(), p, Protocol)
	if err != nil {
		return nil, err
	}
	c.conns[p] = conn
	return conn, nil
}

// first calls fn on cm's nodes in turn until one answers; an answer about the request
// is the answer. It waits for a cm node to reach as untilReached does.
func (c *Certificates) first(ctx context.Context, fn func(api unary) error) error {
	return untilReached(ctx, c.node, func() (bool, error) {
		targets := found(c.node)
		if len(targets) == 0 {
			return false, ErrNoPeers
		}
		var (
			failures []error
			reached  bool
		)
		for _, p := range targets {
			api, err := c.at(p)
			if err == nil {
				err = fn(api)
			}
			switch connect.CodeOf(err) {
			case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeNotFound, connect.CodeUnimplemented:
				return true, Unwire(err)
			}
			if err == nil {
				return true, nil
			}
			reached = reached || !rpc.Unreached(err)
			failures = append(failures, fmt.Errorf("%s: %w", p, err))
		}
		return reached, errors.Join(failures...)
	})
}

// Unwire is a cm node's refusal as this package's sentinel, so a caller tells a name
// outside its zone, an unproven domain and a cloud issuing nothing apart.
func Unwire(err error) error {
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
func (c *Certificates) Certificate(ctx context.Context, name string) (tls.Certificate, error) {
	name = Normal(name)
	if !c.cfg.ACME.Enabled {
		return tls.Certificate{}, fmt.Errorf("%w: %s", ErrDisabled, name)
	}
	if !c.cfg.InZone(name) {
		return tls.Certificate{}, fmt.Errorf("%w: %s is not in %s", ErrNotZone, name, c.cfg.Zone)
	}
	return c.certificate(ctx, certRead{name: c.cfg.Served(name)})
}

// certificate is what r reads, read again as the node's rpc.Retry says while the read
// reaches no cm node.
func (c *Certificates) certificate(ctx context.Context, r certRead) (tls.Certificate, error) {
	var (
		cert *tls.Certificate
		err  error
	)
	// Do's own error is the last attempt's, which err holds.
	rpc.RetryOf(c.node).Do(ctx, func() error {
		cert, err = c.certs.Get(ctx, r)
		if unreached(err) {
			return err
		}
		return nil
	})
	if err != nil {
		return tls.Certificate{}, err
	}
	return *cert, nil
}

// Ordering is whether the cloud orders certificates from a CA, so that a CA's
// HTTP-01 challenges are its to answer. A cloud that does not serves only what was
// uploaded to it.
func (c *Certificates) Ordering() bool { return c.cfg.ACME.Enabled }

// Challenge is the HTTP-01 answer for token on host: the key authorization of a
// challenge cm holds open, asked of cm every time, so a token is answered from the
// moment its order opens it and not after it is decided. ErrNoAnswer when cm holds
// none open for them; ErrDisabled in a cloud ordering nothing.
func (c *Certificates) Challenge(ctx context.Context, host, token string) (string, error) {
	if !c.cfg.ACME.Enabled {
		return "", ErrDisabled
	}
	if _, ok := answerKey(host, token); !ok {
		return "", ErrNoAnswer
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var answer string
	err := c.first(ctx, func(api unary) error {
		res, err := api.Challenge(ctx, connect.NewRequest(&cmv1.ChallengeRequest{Host: Normal(host), Token: token}))
		if err == nil {
			answer = res.Msg.GetKeyAuthorization()
		}
		return err
	})
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound:
		return "", ErrNoAnswer
	case err != nil:
		return "", err
	}
	return answer, nil
}

// GetCertificate is a tls.Config's: the certificate for the handshake's name.
func (c *Certificates) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	name := Normal(hello.ServerName)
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
func (c *Certificates) TLSConfig() *tls.Config {
	return &tls.Config{GetCertificate: c.GetCertificate, MinVersion: tls.VersionTLS12}
}
