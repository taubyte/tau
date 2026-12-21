package client

import (
	"context"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/protocolcache"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// Reader is the slice of a manifests node a node reads what it serves through.
type Reader interface {
	Object(ctx context.Context, id ObjectID) ([]byte, error)
	ResolveView(ctx context.Context, project, environment, destination string) (ViewPointer, error)
	ResolveHost(ctx context.Context, fqdn string) (project, environment string, err error)
	Assigned(ctx context.Context, destination string) ([]Assignment, error)
}

var _ Reader = (*Client)(nil)

// DialReader is a client of manifests at id, as a reader.
func DialReader(h host.Host, id libp2ppeer.ID) (Reader, error) { return NewClient(h, id) }

// Views is manifests as the services of an instance read it: the manifests nodes
// discovery names, this one first when it runs manifests, and every deployment as
// the view placed in the instance's region, so nothing placed elsewhere reaches it.
//
// MANIFESTS IS READ THROUGH WHAT THIS NODE KEEPS. A name, a view and which
// deployments are placed in the region are cached until a manifests node watching
// them says they changed (see pkg/protocolcache), so a request reads none of them
// over the wire, a name nobody claims included.
type Views struct {
	h      service.Host
	reach  *rpc.Reacher[Reader]
	region string

	w        *protocolcache.Watcher[*Client]
	hosts    *protocolcache.Cache[*Client, hostRead, hostAnswer]
	views    *protocolcache.Cache[*Client, viewRead, ViewPointer]
	assigned *protocolcache.Cache[*Client, assignedRead, []Assignment]
}

var (
	_ Source = (*Views)(nil)
)

// ViewsOn is manifests as services on h read it. A cloud with no regions is read
// as schema.DefaultRegion, the one destination of a build with none.
func ViewsOn(h service.Host) *Views {
	return NewViews(h, discovered{h}, protocolcache.DefaultWatcherLimits, ViewsLimits)
}

// ViewsLimits are the bounds of the answers ViewsOn caches: an answer no session
// watches lasts the deploy budget.
var ViewsLimits = protocolcache.CacheLimits{Max: 1 << 14, Watched: 10 * time.Minute, Unwatched: DefaultTTL}

// NewViews is manifests as services on h read it, reaching the nodes from names,
// within these bounds.
func NewViews(h service.Host, from protocolcache.Nodes[*Client], wl protocolcache.WatcherLimits, kl protocolcache.CacheLimits) *Views {
	region := h.Region()
	if region == "" {
		region = schema.DefaultRegion
	}
	w := protocolcache.NewWatcher(from, wl)
	return &Views{
		h: h, reach: service.Reach(h, Protocol, DialReader), region: region, w: w,
		hosts:    protocolcache.NewCache[*Client, hostRead, hostAnswer](w, kl, Answers{}),
		views:    protocolcache.NewCache[*Client, viewRead, ViewPointer](w, kl, Answers{}),
		assigned: protocolcache.NewCache[*Client, assignedRead, []Assignment](w, kl, Answers{}),
	}
}

// Held is how many answers of each kind Views keeps.
type Held struct{ Hosts, Views, Assigned int }

// Held is what these views keep now.
func (v *Views) Held() Held {
	return Held{Hosts: v.hosts.Len(), Views: v.views.Len(), Assigned: v.assigned.Len()}
}

// Live is how many manifests nodes these views hold a live session on.
func (v *Views) Live() int { return v.w.Live() }

// Resolve is the view of project's environment placed in this instance's region.
func (v *Views) Resolve(ctx context.Context, project, environment string) (Pointer, error) {
	p, err := v.views.Get(ctx, viewRead{project: project, environment: environment, destination: v.region})
	if err != nil {
		return Pointer{}, err
	}
	return Pointer{Object: p.Object, Revision: p.Revision, Hosts: p.Hosts}, nil
}

// Object is never kept here: an object is immutable, and a cache of compiled
// projects keeps what it parsed from one.
func (v *Views) Object(ctx context.Context, id ObjectID) (out []byte, err error) {
	err = v.reach.Do(ctx, func(r Reader) error {
		out, err = r.Object(ctx, id)
		return err
	})
	return out, err
}

// ResolveHost is the deployment a domain names.
func (v *Views) ResolveHost(ctx context.Context, fqdn string) (string, string, error) {
	a, err := v.hosts.Get(ctx, hostRead{fqdn: CanonicalHost(fqdn)})
	return a.project, a.environment, err
}

// Assigned is every deployment placed in this instance's region.
func (v *Views) Assigned(ctx context.Context) ([]Assignment, error) {
	return v.assigned.Get(ctx, assignedRead{destination: v.region})
}

// Tell has to told whenever an answer read here changes: a name, a view, or which
// deployments are placed in this instance's region.
func (v *Views) Tell(to protocolcache.Changed) {
	v.hosts.Tell(to)
	v.views.Tell(to)
	v.assigned.Tell(to)
}

// Close releases the streams to manifests nodes elsewhere, and what was kept through them.
func (v *Views) Close() error {
	v.w.Close()
	return v.reach.Close()
}
