// Package placement knows where everything in its region runs, the cloud's in OSS,
// and stays off the request path (D14, D15).
//
// Gateways, proxies, workers, primitives and streams report their capacity and
// their placements with Update; the collector feeds those into placement's
// database, a musql database on a raft group of placement's nodes. Nothing reads
// the database directly: readers ask query (Advise, Provision, and Listeners, which
// proxy resources a proxy carries), which looks at the manifests and the region's
// policy, and cache what they read through pkg/protocolcache, told when it changes. A garbage collector, on the node leading
// the group, checks placements with the services that reported them, forgets what a
// service it cannot reach held once it has been silent past the policy, and cleans
// up what is stale.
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
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/placement/client"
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

// hostConfig is what placement reads off its node: the cloud's zone, which completes
// a generated host.
type hostConfig struct {
	CloudFqdn string `yaml:"cloudfqdn,omitempty"`
}

// New makes placement on its node.
func New(h service.Host, opts ...Option) (service.Service, error) {
	o := options{limits: protocolcache.DefaultLimits, sweep: sweepEvery}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, fmt.Errorf("placement: %w", err)
		}
	}
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return nil, fmt.Errorf("placement: %w", err)
	}
	return &server{h: h, o: o, cloud: cfg.CloudFqdn}, nil
}

type server struct {
	h     service.Host
	o     options
	cloud string

	host     host.Host
	region   *cm.Settings
	watches  *protocolcache.Server
	db       *raftsql.Database
	store    *store
	views    *manifests.Views
	projects *manifests.Cache[*specs.Project]
	server   *rpc.Server

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	lifecycle sync.Mutex
	closed    bool
}

func (srv *server) Descriptor() service.Descriptor { return client.Descriptor }

// Start runs placement on its node: its database on the node's raft groups, its
// answers on its protocol, and its garbage collector.
func (srv *server) Start(ctx context.Context) error {
	h, o := srv.h, srv.o
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return errors.New("placement: its node opens no raft groups")
	}
	srv.ctx, srv.cancel = context.WithCancel(context.Background())
	srv.host = h.Peer().Host()
	srv.region = cm.New(h.Peer()).Settings()
	srv.watches = protocolcache.NewServer(o.limits, nil)
	db, err := raftsql.Open(ctx, raftsql.Config{
		Root: h.Root(), Name: client.Descriptor.Name, Protocol: client.Protocol,
		Groups: groups, Node: h.Peer(), Changes: srv.watches,
	})
	if err != nil {
		srv.Close()
		return fmt.Errorf("placement: %w", err)
	}
	srv.db = db
	srv.store = &store{db: db, now: h.Now}
	srv.views = manifests.New(h.Peer()).Views(h.Region())
	srv.views.Tell(relayed{srv.watches})
	if srv.projects, err = manifests.NewCache(srv.views, specs.Load); err != nil {
		srv.Close()
		return fmt.Errorf("placement: %w", err)
	}
	if srv.server, err = rpc.Listen(ctx, srv.host, client.Protocol, srv.mount()); err != nil {
		srv.Close()
		return fmt.Errorf("placement: listen on %s: %w", client.Protocol, err)
	}
	h.Serve(client.Protocol, srv)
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
