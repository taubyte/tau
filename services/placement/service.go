// Package placement knows where everything in its region runs, the cloud's in OSS,
// and stays off the request path (D14, D15).
//
// Gateways, proxies, workers, primitives and streams report their capacity and
// their placements with Update; the collector feeds those into placement's
// database, a musql database on a raft group of placement's nodes. Nothing reads
// the database directly: readers ask query (Advise, Provision), which looks at the
// manifests and the region's policy, and cache what they read through
// pkg/protocolcache, told when it changes. A garbage collector, on the node leading
// the group, checks placements with the services that reported them, asks stats
// since when a node it cannot reach has been gone, and cleans up what is stale.
package placement

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/cm/settings"
	"github.com/taubyte/tau/services/manifests"
)

// sweepEvery is how often the garbage collector looks for what is stale.
const sweepEvery = 10 * time.Second

var errClosed = errors.New("placement: closed")

// Option configures placement.
type Option func(*options) error

type options struct {
	limits protocolcache.Limits
	sweep  time.Duration
}

func withSweep(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("a sweep runs every positive time")
		}
		o.sweep = d
		return nil
	}
}

// New is placement, unstarted; Start builds it from its instance.
func New(opts ...Option) service.Service { return &server{opts: opts} }

type server struct {
	opts []Option

	host     host.Host
	region   *settings.Client
	watches  *protocolcache.Server
	db       *raftsql.Database
	store    *store
	views    *manifests.Views
	projects *manifests.Cache[*specs.Project]
	stats    Stats
	server   *rpc.Server

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	lifecycle sync.Mutex
	closed    bool
}

// Start runs placement on an instance: its database on the instance's raft groups,
// its answers on its protocol, and its garbage collector.
func (srv *server) Descriptor() service.Descriptor { return Descriptor }

func (srv *server) Start(ctx context.Context, h service.Host) error {
	o := options{limits: protocolcache.DefaultLimits, sweep: sweepEvery}
	for _, apply := range srv.opts {
		if err := apply(&o); err != nil {
			return fmt.Errorf("placement: %w", err)
		}
	}
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return errors.New("placement: its node opens no raft groups")
	}
	srv.ctx, srv.cancel = context.WithCancel(context.Background())
	srv.host = h.Peer().Host()
	srv.region = settings.On(h)
	srv.watches = protocolcache.NewServer(o.limits, nil)
	db, err := raftsql.Open(ctx, raftsql.Config{
		Root: h.Root(), Name: Descriptor.Name, Protocol: Protocol,
		Groups: groups, Host: srv.host, Peers: h, Changes: srv.watches,
	})
	if err != nil {
		srv.Close()
		return fmt.Errorf("placement: %w", err)
	}
	srv.db = db
	srv.store = &store{db: db, now: h.Now}
	srv.views = manifests.ViewsOn(h)
	if srv.projects, err = manifests.NewCache(srv.views, specs.Load); err != nil {
		srv.Close()
		return fmt.Errorf("placement: %w", err)
	}
	srv.stats, _ = service.Get[Stats](h)
	if srv.server, err = rpc.Listen(ctx, srv.host, Protocol, srv.mount()); err != nil {
		srv.Close()
		return fmt.Errorf("placement: listen on %s: %w", Protocol, err)
	}
	h.Serve(Protocol, srv)
	srv.wg.Add(1)
	go srv.collect(o.sweep)
	return nil
}

func (srv *server) mount() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle(placementv1connect.NewPlacementServiceHandler(handler{srv}, codec.Option()))
	srv.db.Mount(mux)
	return mux
}

// Close stops serving and closes what Start opened.
func (srv *server) Close() error {
	srv.lifecycle.Lock()
	if srv.closed {
		srv.lifecycle.Unlock()
		return nil
	}
	srv.closed = true
	srv.lifecycle.Unlock()
	if srv.cancel != nil {
		srv.cancel()
	}
	srv.wg.Wait()
	var errs []error
	if srv.server != nil {
		errs = append(errs, srv.server.Close())
	}
	if srv.views != nil {
		errs = append(errs, srv.views.Close())
	}
	if srv.db != nil {
		errs = append(errs, srv.db.Close())
	}
	if srv.region != nil {
		errs = append(errs, srv.region.Close())
	}
	if srv.watches != nil {
		srv.watches.Close()
	}
	return errors.Join(errs...)
}

func (srv *server) closing() error {
	srv.lifecycle.Lock()
	defer srv.lifecycle.Unlock()
	if srv.closed {
		return errClosed
	}
	return nil
}
