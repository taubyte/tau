package worker

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// A service's author sets how few and how many instances run, and placement keeps
// the count between them. This worker runs the instances placement has it carry,
// kept through reaping. A stateful service's first instance here, for a request or
// to carry it, waits for placement's grant; a stateless one starts without asking,
// as a function does, and placement's collector has the nodes past its most release
// it.

const (
	// standEvery is how often the worker asks placement which services it carries.
	standEvery = 10 * time.Second

	// grantFor is how long a service placement granted is reported held before its
	// instance runs: a container's image may still be pulling.
	grantFor = time.Minute
)

// Carrier is placement as a worker asks it which services to carry.
// *services/placement/client.Client is one.
type Carrier interface {
	Carrying(ctx context.Context, service, resource string, self libp2ppeer.ID) (bool, error)
}

// warmth is what the worker reads of its pool: how many instances of a spec it
// holds, and every spec it holds one of, and how it lets a spec's instances go.
// *invoke.Pool is one.
type warmth interface {
	Warm(invoke.Spec) int
	Held(dst []invoke.Spec) []invoke.Spec
	Release(invoke.Spec)
}

// running is the workloads this worker runs instances of, and the services
// placement granted it lately, by the handle placement knows each by: what it
// reports holding.
type running struct {
	pool warmth
	now  func() time.Time

	mu sync.Mutex
	by map[string]ran
}

// ran is one service run here, and since when placement granted it, zero when it
// was not asked.
type ran struct {
	spec    invoke.Spec
	granted time.Time
}

func newRunning(pool warmth, now func() time.Time) *running {
	return &running{pool: pool, now: now, by: map[string]ran{}}
}

func (r *running) saw(spec invoke.Spec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	handle := engine.HandleOf(spec)
	r.by[handle] = ran{spec: spec, granted: r.by[handle].granted}
}

func (r *running) grant(spec invoke.Spec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.by[engine.HandleOf(spec)] = ran{spec: spec, granted: r.now()}
}

// held is the handles of the workloads with an instance here, so a caller placement
// advises is sent where the one it calls is hot, and of the services granted lately,
// sorted; the rest are forgotten.
func (r *running) held() []string {
	warm := r.pool.Held(nil)
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(warm)+len(r.by))
	for _, spec := range warm {
		out = append(out, engine.HandleOf(spec))
	}
	for handle, it := range r.by {
		if r.pool.Warm(it.spec) == 0 && (it.granted.IsZero() || r.now().Sub(it.granted) >= grantFor) {
			delete(r.by, handle)
			continue
		}
		out = append(out, handle)
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// release lets go of every instance of the stateless service handle names, which
// the next report then does not name. A stateful one is kept: its instances own what
// they hold.
func (r *running) release(handle string) error {
	kept := fmt.Errorf("%w: %s is stateful", placements.ErrKept, handle)
	r.mu.Lock()
	it, ran := r.by[handle]
	r.mu.Unlock()
	if ran && !it.spec.Stateless {
		return kept
	}
	var let []invoke.Spec
	for _, spec := range r.pool.Held(nil) {
		if engine.HandleOf(spec) != handle {
			continue
		}
		if !spec.Stateless {
			return kept
		}
		let = append(let, spec)
	}
	for _, spec := range let {
		r.pool.Release(spec)
	}
	return nil
}

// provisioned is the pool the worker runs through, asking placement's permission
// before it starts a stateful service's first instance on this node: the service may
// be at its most instances elsewhere. A placement that cannot be asked does not hold
// a request up.
type provisioned struct {
	*invoke.Pool
	placement Provisioner
	running   *running
}

var _ engine.Pool = provisioned{}

func (p provisioned) admit(ctx context.Context, spec invoke.Spec) error {
	if spec.Kind != specs.KindService || spec.Stateless {
		return nil
	}
	if p.Pool.Warm(spec) > 0 {
		p.running.saw(spec)
		return nil
	}
	asking, cancel := context.WithTimeout(ctx, askFor)
	allowed, reason, err := ask(asking, p.placement, engine.HandleOf(spec))
	cancel()
	switch {
	case err != nil:
		p.running.saw(spec)
	case !allowed:
		return fmt.Errorf("%w: %s: %s", ErrRefused, engine.HandleOf(spec), reason)
	default:
		p.running.grant(spec)
	}
	return nil
}

// ask is placement's answer about a first instance of handle here, asked again while
// it answers Unavailable or the ask never reached it, until ctx ends the wait.
func ask(ctx context.Context, placement Provisioner, handle string) (allowed bool, reason string, err error) {
	rpc.Retry{}.Do(ctx, func() error {
		allowed, reason, err = placement.Provision(ctx, engine.Descriptor.Name, handle)
		if rpc.Unreached(err) || connect.CodeOf(err) == connect.CodeUnavailable {
			return err
		}
		return nil
	})
	return allowed, reason, err
}

func (p provisioned) Do(ctx context.Context, spec invoke.Spec, req *invoke.Request) (*invoke.Response, error) {
	if err := p.admit(ctx, spec); err != nil {
		return nil, err
	}
	return p.Pool.Do(ctx, spec, req)
}

func (p provisioned) Transform(ctx context.Context, spec invoke.Spec, req *invoke.Request) (*invoke.Outcome, error) {
	if err := p.admit(ctx, spec); err != nil {
		return nil, err
	}
	return p.Pool.Transform(ctx, spec, req)
}

func (p provisioned) Direct(ctx context.Context, spec invoke.Spec, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	if err := p.admit(ctx, spec); err != nil {
		return nil, err
	}
	return p.Pool.Direct(ctx, spec, conn, peeked)
}

func (p provisioned) Authorize(ctx context.Context, spec invoke.Spec, conn *invoke.Connection) (*invoke.Verdict, error) {
	if err := p.admit(ctx, spec); err != nil {
		return nil, err
	}
	return p.Pool.Authorize(ctx, spec, conn)
}

func (p provisioned) Route(ctx context.Context, spec invoke.Spec, req *invoke.Request) (*invoke.Routing, error) {
	if err := p.admit(ctx, spec); err != nil {
		return nil, err
	}
	return p.Pool.Route(ctx, spec, req)
}

func (p provisioned) Conn(ctx context.Context, spec invoke.Spec, port string) (net.Conn, error) {
	if err := p.admit(ctx, spec); err != nil {
		return nil, err
	}
	return p.Pool.Conn(ctx, spec, port)
}

// scaled is the services this worker holds, and how to run one.
// *services/worker/engine.Service is one.
type scaled interface {
	Services(ctx context.Context) []engine.Scaled
	Resolve(ctx context.Context, t engine.Target) (invoke.Spec, error)
}

// stander keeps a spec's instance running, and lets it go. *invoke.Pool is one.
type stander interface {
	Stand(ctx context.Context, spec invoke.Spec) error
	Sit(spec invoke.Spec)
}

// standing keeps an instance of each service with a floor that placement has this
// node carry, and lets go of those it no longer does.
type standing struct {
	services    scaled
	pool        stander
	carrier     Carrier
	provisioner Provisioner
	self        libp2ppeer.ID
	running     *running

	stood map[string]invoke.Spec
}

// step is one pass. A service placement cannot be asked about keeps what it had,
// and a stateful one it does not stand yet stands only once placement grants it: a
// reader that has not seen the other holders may say carry to two nodes, and the
// grant is counted where they are written. A stateless one stands without asking;
// one carried twice is released by placement's collector.
func (s *standing) step(ctx context.Context) {
	if s.stood == nil {
		s.stood = map[string]invoke.Spec{}
	}
	wanted := map[string]bool{}
	for _, svc := range s.services.Services(ctx) {
		if svc.Min < 1 {
			continue
		}
		carry, err := s.carrier.Carrying(ctx, engine.Descriptor.Name, svc.Handle, s.self)
		if err != nil {
			_, wanted[svc.Handle] = s.stood[svc.Handle]
			continue
		}
		if !carry {
			continue
		}
		spec, err := s.services.Resolve(ctx, svc.Target)
		if err != nil {
			logger.Warnf("standing %s: %v", svc.Handle, err)
			continue
		}
		if _, held := s.stood[svc.Handle]; !held && !svc.Stateless {
			asking, cancel := context.WithTimeout(ctx, askFor)
			allowed, _, err := s.provisioner.Provision(asking, engine.Descriptor.Name, svc.Handle)
			cancel()
			if err != nil || !allowed {
				continue
			}
			s.running.grant(spec)
		}
		if err := s.pool.Stand(ctx, spec); err != nil {
			logger.Warnf("standing %s: %v", svc.Handle, err)
			continue
		}
		if was, ok := s.stood[svc.Handle]; ok && (was.Revision != spec.Revision || was.Artifact != spec.Artifact || was.Runtime != spec.Runtime) {
			s.pool.Sit(was)
		}
		s.stood[svc.Handle] = spec
		s.running.saw(spec)
		wanted[svc.Handle] = true
	}
	for handle, spec := range s.stood {
		if !wanted[handle] {
			s.pool.Sit(spec)
			delete(s.stood, handle)
		}
	}
}

// stand runs standing until ctx ends.
func (n *Service) stand(ctx context.Context, done chan struct{}) {
	defer close(done)
	s := &standing{services: n.worker, pool: n.pool, carrier: n.placement, provisioner: n.placement, self: n.host.Peer().ID(), running: n.running}
	tick := time.NewTicker(standEvery)
	defer tick.Stop()
	for {
		s.step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
