package client

import (
	"context"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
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

var _ Reader = (*Remote)(nil)

// readers dials manifests as a node reads it.
type readers struct{}

func (readers) Dial(h host.Host, id libp2ppeer.ID) (Reader, error) { return dial(h, id) }

// Views is manifests as a node reads it: the manifests nodes discovery names, this
// one first when it runs manifests, and every deployment as the view placed in one
// region, so nothing placed elsewhere reaches it.
//
// MANIFESTS IS READ THROUGH WHAT THIS NODE KEEPS. A name, a view and which
// deployments are placed in the region are cached until a manifests node watching
// them says they changed (see pkg/protocolcache), so a request reads none of them
// over the wire, a name nobody claims included.
type Views struct {
	reach  *rpc.Reacher[Reader]
	region string

	w         *protocolcache.Watcher[*Remote]
	hosts     *protocolcache.Cache[*Remote, hostRead, hostAnswer]
	views     *protocolcache.Cache[*Remote, viewRead, ViewPointer]
	assigned  *protocolcache.Cache[*Remote, assignedRead, []Assignment]
	artifacts *protocolcache.Cache[*Remote, artifactRead, Artifact]
}

var (
	_ Source = (*Views)(nil)
)

// ViewsLimits are the bounds of the answers Views caches: an answer no session
// watches lasts the deploy budget.
var ViewsLimits = protocolcache.CacheLimits{Max: 1 << 14, Watched: 10 * time.Minute, Unwatched: DefaultTTL}

func newViews(n taupeer.Node, region string, kl protocolcache.CacheLimits) *Views {
	if region == "" {
		region = schema.DefaultRegion
	}
	w := protocolcache.NewWatcher(discovered{n}, protocolcache.DefaultWatcherLimits)
	return &Views{
		reach: service.Reach(n, Protocol, readers{}), region: region, w: w,
		hosts:     protocolcache.NewCache[*Remote, hostRead, hostAnswer](w, kl, Answers{}),
		views:     protocolcache.NewCache[*Remote, viewRead, ViewPointer](w, kl, Answers{}),
		assigned:  protocolcache.NewCache[*Remote, assignedRead, []Assignment](w, kl, Answers{}),
		artifacts: protocolcache.NewCache[*Remote, artifactRead, Artifact](w, kl, Answers{}),
	}
}

// Held is how many answers of each kind Views keeps.
type Held struct{ Hosts, Views, Assigned, Artifacts int }

// Held is what these views keep now.
func (v *Views) Held() Held {
	return Held{Hosts: v.hosts.Len(), Views: v.views.Len(), Assigned: v.assigned.Len(), Artifacts: v.artifacts.Len()}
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

// Artifact is the build a resource of a deployment runs.
func (v *Views) Artifact(ctx context.Context, project, environment, resource string) (Artifact, error) {
	return v.artifacts.Get(ctx, artifactRead{project: project, environment: environment, resource: resource})
}

// Tell has to told whenever an answer read here changes: a name, a view, or which
// deployments are placed in this instance's region.
func (v *Views) Tell(to protocolcache.Changed) {
	v.hosts.Tell(to)
	v.views.Tell(to)
	v.assigned.Tell(to)
	v.artifacts.Tell(to)
}

// Close releases the streams to manifests nodes elsewhere, and what was kept through them.
func (v *Views) Close() error {
	v.w.Close()
	return v.reach.Close()
}
