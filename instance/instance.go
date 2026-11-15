// Package instance is the node: it runs, of the services its composer hands it, the
// ones an operator enabled on one machine, in the order handed, and gives each what
// the node holds that a service cannot build for itself: the databases it shares,
// the consensus groups it opens, how it finds a peer, and what the composer gave it.
// It names no service and imports none (D112): the binary composes.
//
// It binds nothing (Handler returns what the node serves over HTTP for the caller
// to serve) and builds no host, pubsub or datastore, so dream can run several nodes
// in one process.
package instance

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
)

// Node is everything this machine runs.
type Instance struct {
	cfg  Config
	opts options

	// ships is every service the node was handed; services those it runs.
	ships handed

	// peer is what this instance is made from; host and pubsub are its, dbs the
	// replicated databases opened over it.
	peer.Node

	dbs *databases

	// services is what this instance runs; running is every service running here,
	// and what the node gives them, for the others to Get.
	services  []named
	runningMu sync.Mutex
	running   []service.Running

	// closers are everything opened, in order; Close walks them backwards.
	closersMu sync.Mutex
	closers   []io.Closer

	// finder is how a service here finds a peer: p2p discovery by protocol. served
	// is the node's whole answer, itself first for what it runs.
	finder *finder
	served *service.Served

	// loopsStop ends the node's own loop, and retentionDone is closed once it has.
	loopsStop     context.CancelFunc
	retentionDone chan struct{}

	startMu   sync.Mutex
	started   bool
	closeOnce sync.Once
	closeErr  error
}

// New makes a node of p that runs, of the services its composer hands it, those
// cfg names, in the order handed. It binds nothing and starts nothing.
func New(p peer.Node, cfg Config, services []service.Service, opts ...Option) (*Instance, error) {
	installTracerProvider()

	var o options
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, fmt.Errorf("node: option: %w", err)
		}
	}

	ships := handed(services)
	if err := ships.check(); err != nil {
		return nil, err
	}
	cfg, err := cfg.withDefaults(ships)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, ErrNoPeer
	}
	n := &Instance{cfg: cfg, opts: o, Node: p, ships: ships, dbs: newDatabaseSet(p, o.opener)}
	// IN THE ORDER HANDED, which is the order they start in, not the file's.
	for _, s := range ships {
		name := s.Descriptor().Name
		if cfg.runs(name) {
			n.services = append(n.services, named{name: name, service: s})
		}
	}
	// The databases every service on this node shares, and the consensus groups
	// each opens for itself.
	n.provide("", n.dbs)
	n.provide("", groups{n})
	// The services this node runs, in its report from the first: a node is routed to
	// for them as soon as it says anything.
	n.provide("", configured{n})
	// Every service name a node of this cloud can run.
	n.provide("", catalog{n})
	// Closed last: every service closes the databases it opened before them.
	n.closers = append(n.closers, n.dbs)
	// How every service here finds a peer serving a protocol.
	n.finder = &finder{n: n}
	n.served = service.NewServed(p.Host(), n.finder, cfg.Clients.Retry)
	n.closers = append(n.closers, n.finder)
	if err := n.openProvided(); err != nil {
		n.Close()
		return nil, err
	}
	return n, nil
}

// configured is the services this node runs, as its report names them.
type configured struct{ n *Instance }

func (c configured) Services() []string { return append([]string(nil), c.n.cfg.Services...) }

// Start starts every configured service, in the catalog's order, advertises what they
// serve, and follows the region's retention. Calling it twice, or after Close, is an
// error rather than a second listener leaking.
func (n *Instance) Start(ctx context.Context) error {
	n.startMu.Lock()
	defer n.startMu.Unlock()

	if n.started {
		return errors.New("node: already started")
	}
	if err := n.startTakingGenesis(ctx); err != nil {
		return err
	}
	n.advertise()

	// THE LOOP OUTLIVES THE CALL THAT STARTED IT, so it takes a context of its own
	// that Close cancels.
	loopCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	n.loopsStop = stop
	n.retentionDone = make(chan struct{})
	go func() {
		defer close(n.retentionDone)
		n.followRetention(loopCtx)
	}()

	n.started = true
	return nil
}

// addCloser records something to close with the node. It is safe from any
// goroutine.
func (n *Instance) addCloser(c io.Closer) {
	n.closersMu.Lock()
	n.closers = append(n.closers, c)
	n.closersMu.Unlock()
}

// Handler is what this node serves on the internet (D111): each public service it
// runs at <name>.tau.<cloud>, routed by host name, and everything else to its
// gateway. Nil when it runs neither.
func (n *Instance) Handler() http.Handler {
	if n.front() == nil && !n.servesPublic() {
		return nil
	}
	return byHost{n}
}

// TLSConfig is what a composer serving Handler over TLS answers handshakes with: a
// public service's name, <name>.tau.<cloud>, with that service's certificate, and
// every other name with the front's. Nil when the node serves nothing over HTTP.
func (n *Instance) TLSConfig() *tls.Config {
	if n.Handler() == nil {
		return nil
	}
	return &tls.Config{GetCertificate: n.certificate, MinVersion: tls.VersionTLS12}
}

func (n *Instance) certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if p, ok := n.public(n.serviceNamed(hello.ServerName)); ok {
		return p.Certificate(hello)
	}
	if f := n.front(); f != nil {
		return f.Certificate(hello)
	}
	return nil, fmt.Errorf("instance: this node serves nothing at %s", hello.ServerName)
}

// front is what answers this node's HTTP for every other name once started, or nil:
// a public service answers its own name, never the others.
func (n *Instance) front() service.Front {
	for _, r := range n.runningNow() {
		f, ok := r.Service.(service.Front)
		if _, public := r.Service.(service.Public); ok && !public {
			return f
		}
	}
	return nil
}

// Close stops everything, in the reverse of the order it was opened. It is
// idempotent, and it closes what was built even when Start was never called.
func (n *Instance) Close() error {
	n.closeOnce.Do(func() {
		if n.loopsStop != nil {
			n.loopsStop()
			<-n.retentionDone
		}
		n.closersMu.Lock()
		closers := append([]io.Closer(nil), n.closers...)
		n.closersMu.Unlock()
		for i := len(closers) - 1; i >= 0; i-- {
			if err := closers[i].Close(); err != nil && n.closeErr == nil {
				n.closeErr = err
			}
		}
	})
	return n.closeErr
}

// Services is what this node runs, for an operator asking.
func (n *Instance) Services() []string { return append([]string(nil), n.cfg.Services...) }

// closerFunc adapts a plain stop function to io.Closer.
type closerFunc func()

func (f closerFunc) Close() error { f(); return nil }
