package placement

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/taubyte/tau/pkg/rendezvous"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// policy is the region's placement settings, cm's, each a default where cm
// answers none.
type policy struct {
	candidates  int
	stale, gone time.Duration
	load        int
}

// band is where handling sits against the policy's load: under a quarter of it,
// under it, or past it. A report whose handling changes band tells readers, since
// how many nodes should hold a resource moves with it.
func (p policy) band(handling uint64) int {
	switch {
	case p.load <= 0 || handling >= uint64(p.load):
		return 2
	case handling*4 < uint64(p.load):
		return 0
	}
	return 1
}

// paired puts a workload's pair first among the nodes holding it, so it stays hot
// on a couple of them and spreads when they are busy: the two that rendezvous ranks
// highest for the resource, the one in the lower band of handling first and the
// higher ranked on a tie, each with every socket it holds. The other holders keep
// their order. Bands are what a report tells readers of, so every placement node
// orders the pair the same from the same state and a reader hears when it turns. A
// resource naming no workload of a deployment keeps the order it came in.
func (p policy) paired(resource string, holders []candidate) {
	project, environment, id := specs.SplitHandle(resource)
	if project == "" || environment == "" || id == "" {
		return
	}
	var peers []rendezvous.Peer
	for _, c := range holders {
		if !slices.ContainsFunc(peers, func(o rendezvous.Peer) bool { return o.ID == c.peer }) {
			peers = append(peers, rendezvous.Peer{ID: c.peer, Accepts: true})
		}
	}
	if len(peers) < 2 {
		return
	}
	pair := rendezvous.Desired(resource, peers, 2)
	if p.band(handlingOf(holders, pair[1])) < p.band(handlingOf(holders, pair[0])) {
		pair[0], pair[1] = pair[1], pair[0]
	}
	slices.SortStableFunc(holders, func(a, b candidate) int {
		return cmp.Compare(placeIn(pair, a.peer), placeIn(pair, b.peer))
	})
}

// handlingOf is what peer reported it is handling, read off its first socket.
func handlingOf(holders []candidate, peer string) uint64 {
	return holders[slices.IndexFunc(holders, func(c candidate) bool { return c.peer == peer })].handling
}

// placeIn is where peer sorts against pair: its place in it, or after both.
func placeIn(pair []string, peer string) int {
	if i := slices.Index(pair, peer); i >= 0 {
		return i
	}
	return len(pair)
}

// carriers is how many of a resource's candidates to use now, within b: the first
// holding it, and each next while every one in use is past the load; once every
// holder is, one more not holding it yet, to grow onto. Holders come with a
// workload's pair first, the less busy of it first, then ranked by room, then load,
// so the ones in use are the least busy of those it stays hot on. With nobody holding
// it, the first candidate.
func (p policy) carriers(cs []candidate, b bounds) int {
	var holders []uint64
	held, nodes := map[string]bool{}, map[string]bool{}
	for _, c := range cs {
		nodes[c.peer] = true
		if c.holds && !held[c.peer] {
			held[c.peer] = true
			holders = append(holders, c.handling)
		}
	}
	n := 1
	for n <= len(holders) && p.band(holders[n-1]) == 2 {
		n++
	}
	return within(n, b, len(nodes))
}

// within is n held to b, and to the nodes there are.
func within(n int, b bounds, nodes int) int {
	n = max(n, b.least)
	if b.most > 0 {
		n = min(n, b.most)
	}
	return min(n, nodes)
}

func (srv *server) policy(ctx context.Context) policy {
	d := cm.Defaults()
	p := policy{candidates: d.PlacementCandidates, stale: d.PlacementStale, gone: d.PlacementGone, load: d.PlacementLoad}
	r, err := srv.region.Settings(ctx)
	if err != nil {
		return p
	}
	if r.PlacementCandidates > 0 {
		p.candidates = r.PlacementCandidates
	}
	if r.PlacementStale > 0 {
		p.stale = r.PlacementStale
	}
	if r.PlacementGone > 0 {
		p.gone = r.PlacementGone
	}
	if r.PlacementLoad > 0 {
		p.load = r.PlacementLoad
	}
	return p
}

// bounds is how few and how many nodes should hold a resource: a service's scale,
// and for anything else at least one and no ceiling. stateless is a service whose
// instances past the most the garbage collector releases.
type bounds struct {
	least, most int
	stateless   bool
}

var unbounded = bounds{least: 1}

// allowed is whether resource may run in this region, as the manifests say, and
// within what bounds: a project's deployment must be published in this region's
// view, and a resource of it must be in that view, which holds only what the
// author placed here. What is not a project's, such as a gateway's host, is not
// the manifests' to say.
func (srv *server) allowed(ctx context.Context, resource string) (bool, string, bounds, error) {
	project, environment, id := specs.SplitHandle(resource)
	if project == "" || environment == "" {
		return true, "", unbounded, nil
	}
	p, _, err := srv.projects.At(ctx, manifests.Deployment{Project: project, Environment: environment})
	switch {
	case errors.Is(err, manifests.ErrNotPublished), errors.Is(err, manifests.ErrNoView):
		return false, "not deployed in this region", unbounded, nil
	case err != nil:
		return false, "", unbounded, err
	}
	if id == "" {
		return true, "", unbounded, nil
	}
	kind, scope, name, ok := p.Locate(id)
	if !ok {
		return false, "not placed in this region", unbounded, nil
	}
	if kind != specs.KindService {
		return true, "", unbounded, nil
	}
	r, _, err := p.Resource(scope, kind, name)
	if err != nil {
		return false, "", unbounded, err
	}
	svc := specs.ReadService(r)
	stateless := svc.Stateless != nil && *svc.Stateless
	return true, "", bounds{least: int(svc.Scale.Min), most: int(svc.Scale.Max), stateless: stateless}, nil
}
