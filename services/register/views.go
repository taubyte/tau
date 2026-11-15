package register

import (
	"context"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/protocolcache"
	pkgregister "github.com/taubyte/tau/pkg/register"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// Reader is the slice of a register a node reads what it serves through.
type Reader interface {
	Object(ctx context.Context, id pkgregister.ObjectID) ([]byte, error)
	ResolveView(ctx context.Context, project, environment, destination string) (pkgregister.ViewPointer, error)
	ResolveHost(ctx context.Context, fqdn string) (project, environment string, err error)
}

var (
	_ Reader = (*server)(nil)
	_ Reader = (*Client)(nil)
)

// DialReader is a client of the register at id, as a reader.
func DialReader(h host.Host, id libp2ppeer.ID) (Reader, error) { return NewClient(h, id) }

// Views is the register as the services of an instance read it: the register beside
// them, else the register nodes discovery names, and every deployment as the view
// placed in the instance's region, so nothing placed elsewhere reaches it.
//
// A REGISTER ELSEWHERE IS READ THROUGH WHAT THIS NODE KEEPS. A name and a view are
// cached until a register watching them says they changed (see
// pkg/protocolcache), so a request reads none of them over the wire, a name
// nobody claims included. A register beside them is read directly: it holds every
// answer already.
type Views struct {
	h      service.Host
	reach  *rpc.Reacher[Reader]
	region string

	w     *protocolcache.Watcher[*Client]
	hosts *protocolcache.Cache[*Client, hostRead, hostAnswer]
	views *protocolcache.Cache[*Client, viewRead, pkgregister.ViewPointer]
}

var (
	_ pkgregister.Registry = (*Views)(nil)
)

// ViewsOn is the register as services on h read it. A cloud with no regions is read
// as schema.DefaultRegion, the one destination of a build with none.
func ViewsOn(h service.Host) *Views {
	return viewsOn(h, discovered{h}, protocolcache.DefaultWatcherLimits, viewsLimits)
}

// viewsLimits are the bounds of the answers Views caches: an answer no session
// watches lasts the deploy budget.
var viewsLimits = protocolcache.CacheLimits{Max: 1 << 14, Watched: 10 * time.Minute, Unwatched: pkgregister.DefaultTTL}

func viewsOn(h service.Host, from protocolcache.Nodes[*Client], wl protocolcache.WatcherLimits, kl protocolcache.CacheLimits) *Views {
	region := h.Region()
	if region == "" {
		region = schema.DefaultRegion
	}
	w := protocolcache.NewWatcher(from, wl)
	return &Views{
		h: h, reach: service.Reach(h, Protocol, DialReader), region: region, w: w,
		hosts: protocolcache.NewCache[*Client, hostRead, hostAnswer](w, kl, answers{}),
		views: protocolcache.NewCache[*Client, viewRead, pkgregister.ViewPointer](w, kl, answers{}),
	}
}

// local is the register on this instance, when one runs here: whatever reads as one,
// as Reach finds it.
func (v *Views) local() (Reader, bool) { return service.Local[Reader](v.h, Protocol) }

// Resolve is the view of project's environment placed in this instance's region.
func (v *Views) Resolve(ctx context.Context, project, environment string) (pkgregister.Pointer, error) {
	if s, ok := v.local(); ok {
		return pkgregister.InRegion(s, v.region).Resolve(ctx, project, environment)
	}
	p, err := v.views.Get(ctx, viewRead{project: project, environment: environment, destination: v.region})
	if err != nil {
		return pkgregister.Pointer{}, err
	}
	return pkgregister.Pointer{Object: p.Object, Revision: p.Revision}, nil
}

// Object is never kept here: an object is immutable, and a cache of compiled
// projects keeps what it parsed from one.
func (v *Views) Object(ctx context.Context, id pkgregister.ObjectID) (out []byte, err error) {
	err = v.reach.Do(ctx, func(r Reader) error {
		out, err = r.Object(ctx, id)
		return err
	})
	return out, err
}

// ResolveHost is the deployment a domain names.
func (v *Views) ResolveHost(ctx context.Context, fqdn string) (string, string, error) {
	if s, ok := v.local(); ok {
		return s.ResolveHost(ctx, fqdn)
	}
	a, err := v.hosts.Get(ctx, hostRead{fqdn: pkgregister.CanonicalHost(fqdn)})
	return a.project, a.environment, err
}

// Close releases the streams to registers elsewhere, and what was kept through them.
func (v *Views) Close() error {
	v.w.Close()
	return v.reach.Close()
}
