package cm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"golang.org/x/sync/singleflight"

	"github.com/taubyte/tau/p2p/rpc"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv2 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v2"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v2/cmv2connect"
)

// client.go is how a node gets the certificates its public listener serves: from cm
// (D46). It asks a cm node, its own first, for a name's certificate and key, and
// keeps them until that node says the name has a newer one, or the one held is due.
// HTTP-01 is answered from the cloud's account thumbprint, which cm gives it. It is
// the one helper every public listener takes its certificates from: GetCertificate
// is a tls.Config's.

// ErrNoMembers is a cloud where no node reports this service.
var ErrNoMembers = errors.New("cm: no cm node is reachable")

// cached is a certificate held, the issuance it is, who it was asked for and the cm
// node that handed it out; until is when it is asked for again, zero while a
// session holds it.
type cached struct {
	cert     *tls.Certificate
	issuance string
	owner    custom
	on       peer.ID
	until    time.Time
}

// Client reads the cloud's certificates from cm and keeps them.
type Client struct {
	host    host.Host
	locate  Locator
	cfg     CertificateConfig
	timeout time.Duration
	now     func() time.Time
	logf    func(string, ...any)

	mu       sync.Mutex
	cache    map[string]*cached
	conns    map[peer.ID]*rpc.Client
	watching map[peer.ID]*watching
	// changes counts what each session was told changed, per name, and told is
	// the issuance the last change named, so an answer a change overtook is not
	// kept, and one holding the issuance the change named is.
	changes    map[string]uint64
	told       map[string]string
	refresh    map[string]bool
	thumbprint string
	flight     singleflight.Group

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// also is what ClientOn opened for the client, closed with it.
	also []io.Closer
}

// watching is a session on one cm node.
type watching struct {
	id    string
	ready chan struct{}
	err   error
	stop  func()
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithClientClock injects the clock. Tests use it.
func WithClientClock(now func() time.Time) ClientOption {
	return func(c *Client) { c.now = now }
}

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
		timeout:  30 * time.Second,
		now:      time.Now,
		logf:     func(string, ...any) {},
		cache:    map[string]*cached{},
		conns:    map[peer.ID]*rpc.Client{},
		watching: map[peer.ID]*watching{},
		changes:  map[string]uint64{},
		told:     map[string]string{},
		refresh:  map[string]bool{},
		ctx:      ctx, cancel: cancel,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// Close ends every session and stream.
func (c *Client) Close() error {
	c.cancel()
	c.mu.Lock()
	for _, w := range c.watching {
		w.stop()
	}
	c.mu.Unlock()
	c.wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, conn := range c.conns {
		conn.Close()
		delete(c.conns, id)
	}
	clear(c.cache)
	var errs []error
	for _, also := range c.also {
		errs = append(errs, also.Close())
	}
	c.also = nil
	return errors.Join(errs...)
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
	Obtain(context.Context, *connect.Request[cmv2.ObtainRequest]) (*connect.Response[cmv2.Obtained], error)
	Thumbprint(context.Context, *connect.Request[cmv2.Empty]) (*connect.Response[cmv2.AccountThumbprint], error)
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
	return cmv2connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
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
func (c *Client) first(fn func(p peer.ID, api unary) error) error {
	targets := c.targets()
	if len(targets) == 0 {
		return ErrNoMembers
	}
	var failures []error
	for _, p := range targets {
		api, err := c.at(p)
		if err == nil {
			err = fn(p, api)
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

// Certificate is the certificate for name, a name in the cloud's zone. One past two
// thirds of its life is asked for again in the background, and keeps answering until
// a newer one is.
func (c *Client) Certificate(ctx context.Context, name string) (tls.Certificate, error) {
	name = normal(name)
	if !c.cfg.inZone(name) {
		return tls.Certificate{}, fmt.Errorf("%w: %s is not in %s", ErrNotZone, name, c.cfg.Zone)
	}
	return c.certificate(ctx, c.cfg.served(name), custom{})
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
	return c.certificate(ctx, name, custom{project: project, zone: zone})
}

func (c *Client) certificate(ctx context.Context, name string, owner custom) (tls.Certificate, error) {
	c.mu.Lock()
	hit := c.cache[name]
	c.mu.Unlock()
	if hit != nil && c.now().Before(hit.cert.Leaf.NotAfter) && (hit.until.IsZero() || c.now().Before(hit.until)) {
		if c.due(hit.cert.Leaf) {
			c.refreshInBackground(name, owner)
		}
		return *hit.cert, nil
	}
	res := c.flight.DoChan(name, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), acme.DefaultTimeout+c.timeout)
		defer cancel()
		return c.obtain(ctx, name, owner)
	})
	select {
	case <-ctx.Done():
		return tls.Certificate{}, fmt.Errorf("cm: %s: %w", name, ctx.Err())
	case r := <-res:
		if r.Err != nil {
			return tls.Certificate{}, r.Err
		}
		return *r.Val.(*tls.Certificate), nil
	}
}

func (c *Client) due(leaf *x509.Certificate) bool {
	lifetime := leaf.NotAfter.Sub(leaf.NotBefore)
	return leaf.NotAfter.Sub(c.now()) < lifetime/3
}

func (c *Client) refreshInBackground(name string, owner custom) {
	c.mu.Lock()
	if c.refresh[name] {
		c.mu.Unlock()
		return
	}
	c.refresh[name] = true
	c.mu.Unlock()
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer func() {
			c.mu.Lock()
			delete(c.refresh, name)
			c.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(c.ctx, acme.DefaultTimeout+c.timeout)
		defer cancel()
		if _, err := c.obtain(ctx, name, owner); err != nil {
			c.logf("cm: renewing %s: %v", name, err)
		}
	}()
}

// obtain asks a cm node for name's certificate and key, and keeps them while that
// node's session holds the name: a change it is told drops them.
func (c *Client) obtain(ctx context.Context, name string, owner custom) (*tls.Certificate, error) {
	var out *tls.Certificate
	err := c.first(func(p peer.ID, api unary) error {
		req := connect.NewRequest(&cmv2.ObtainRequest{Name: name, Project: owner.project, Zone: owner.zone})
		session, serr := c.session(ctx, p)
		if serr == nil {
			req.Header().Set(sessionHeader, session)
		}
		c.mu.Lock()
		before := c.changes[name]
		c.mu.Unlock()
		res, err := api.Obtain(ctx, req)
		if err != nil {
			return err
		}
		key := res.Msg.GetKey()
		cert, err := pkgcertificate.KeyPair(append(append([]byte(nil), res.Msg.GetChain()...), key...))
		clear(key)
		if err != nil {
			return err
		}
		if cert.Leaf == nil {
			if cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0]); err != nil {
				return err
			}
		}
		held := &cached{cert: &cert, issuance: res.Msg.GetIssuance(), owner: owner, on: p}
		c.mu.Lock()
		w, watched := c.watching[p]
		bound := res.Header().Get(boundHeader) != "" && watched && w.id == session
		// A change told while the answer was on its way overtook it, unless it named
		// the issuance answered: keep nothing. One that named it was told through the
		// binding, which a change ends, so the name is bound again.
		overtaken := c.changes[name] != before
		rebind := overtaken && c.told[name] != "" && c.told[name] == held.issuance
		if !bound || rebind {
			held.until = c.now().Add(Recheck)
		}
		if !overtaken || rebind {
			c.cache[name] = held
		}
		c.mu.Unlock()
		if rebind {
			c.refreshInBackground(name, owner)
		}
		out = &cert
		return nil
	})
	return out, err
}

// drop forgets name: a cm node said it has a newer issuance, issuance when it could
// read which. A certificate held of that issuance already is kept, and the name
// bound again, since the change ended its binding.
func (c *Client) drop(name, issuance string) {
	c.mu.Lock()
	c.changes[name]++
	c.told[name] = issuance
	held, ok := c.cache[name]
	if !ok || issuance == "" || held.issuance != issuance {
		delete(c.cache, name)
		c.mu.Unlock()
		return
	}
	// A held entry is read outside the lock, so it is replaced, never written.
	again := *held
	again.until = c.now().Add(Recheck)
	c.cache[name] = &again
	c.mu.Unlock()
	c.refreshInBackground(name, held.owner)
}

// dropAll forgets every name bound to w, node's session, which has ended.
func (c *Client) dropAll(node peer.ID, w *watching) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, held := range c.cache {
		if held.on == node && held.until.IsZero() {
			c.changes[name]++
			c.told[name] = ""
			delete(c.cache, name)
		}
	}
	if c.watching[node] == w {
		delete(c.watching, node)
	}
}

// session is this client's session on node, opened on first use.
func (c *Client) session(ctx context.Context, node peer.ID) (string, error) {
	c.mu.Lock()
	w, ok := c.watching[node]
	if !ok {
		wctx, cancel := context.WithCancel(c.ctx)
		w = &watching{ready: make(chan struct{}), stop: cancel}
		c.watching[node] = w
		c.wg.Add(1)
		go c.watch(wctx, node, w)
	}
	c.mu.Unlock()
	select {
	case <-w.ready:
		return w.id, w.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// watch holds a session on node until it ends, dropping what it is told changed,
// and everything bound to it once it ends.
func (c *Client) watch(ctx context.Context, node peer.ID, w *watching) {
	defer c.wg.Done()
	defer c.dropAll(node, w)
	defer w.stop()

	if node == c.host.ID() {
		if s := c.locate.Store(); s != nil {
			c.watchLocal(ctx, s, w)
			return
		}
	}
	conn, err := c.conn(node)
	if err != nil {
		w.err = err
		close(w.ready)
		return
	}
	stream, err := cmv2connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option()).Watch(ctx, connect.NewRequest(&cmv2.Empty{}))
	if err != nil {
		w.err = err
		close(w.ready)
		return
	}
	defer stream.Close()
	if !stream.Receive() || stream.Msg().GetReady() == "" {
		w.err = errors.Join(errors.New("cm: a session that did not open"), stream.Err())
		close(w.ready)
		return
	}
	w.id = stream.Msg().GetReady()
	close(w.ready)
	for stream.Receive() {
		if change := stream.Msg().GetChanged(); change.GetName() != "" {
			c.drop(change.GetName(), change.GetIssuance())
		}
	}
}

// watchLocal holds a session on the store beside this client.
func (c *Client) watchLocal(ctx context.Context, s *Store, w *watching) {
	session, err := s.watches.Open()
	if err != nil {
		w.err = err
		close(w.ready)
		return
	}
	defer s.watches.Close(session)
	w.id = session.ID
	close(w.ready)
	for {
		select {
		case <-ctx.Done():
			return
		case <-session.Wake():
			for _, name := range session.Take() {
				c.drop(name, s.issuanceOf(ctx, name))
			}
		}
	}
}

// Challenge is the HTTP-01 answer for token, from the account thumbprint cm gives.
func (c *Client) Challenge(token string) (string, bool) {
	c.mu.Lock()
	thumbprint := c.thumbprint
	c.mu.Unlock()
	if thumbprint == "" {
		ctx, cancel := context.WithTimeout(c.ctx, c.timeout)
		defer cancel()
		err := c.first(func(_ peer.ID, api unary) error {
			res, err := api.Thumbprint(ctx, connect.NewRequest(&cmv2.Empty{}))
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
