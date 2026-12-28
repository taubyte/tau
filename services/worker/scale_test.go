package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// serviceSpec is a resolved service's spec, named the way the worker names one.
func serviceSpec(id, revision string) invoke.Spec {
	return invoke.Spec{Runtime: "fake", Name: "shop/prod/service/" + id, Project: "shop", Environment: "prod", Kind: specs.KindService, Revision: revision}
}

// warm is the specs a pool holds an instance of, by name.
type warm map[string]invoke.Spec

func (w warm) Warm(spec invoke.Spec) int {
	if _, ok := w[spec.Name]; ok {
		return 1
	}
	return 0
}

func (w warm) Held(dst []invoke.Spec) []invoke.Spec {
	for _, s := range w {
		dst = append(dst, s)
	}
	return dst
}

func (w warm) Release(spec invoke.Spec) {
	for k, s := range w {
		if s.Name == spec.Name && s.Revision == spec.Revision {
			delete(w, k)
		}
	}
}

// statelessSpec is a resolved stateless service's spec.
func statelessSpec(id, revision string) invoke.Spec {
	s := serviceSpec(id, revision)
	s.Stateless = true
	return s
}

// ticking is a clock a test moves.
type ticking struct{ at time.Time }

func (c *ticking) now() time.Time { return c.at }

// A service is reported held while an instance runs, or for a while after placement
// granted it, and forgotten after.
func TestAServiceIsReportedWhileItRunsOrWasGranted(t *testing.T) {
	pool, clock := warm{}, &ticking{at: time.Unix(1000, 0)}
	r := newRunning(pool, clock.now)
	db, api := serviceSpec("db", "r1"), serviceSpec("api", "r1")

	r.grant(db)
	r.saw(api)
	require.Equal(t, []string{"shop/prod/db"}, r.held(), "a service seen with nothing running was reported")

	pool[api.Name] = api
	r.saw(api)
	clock.at = clock.at.Add(grantFor)
	require.Equal(t, []string{"shop/prod/api"}, r.held(), "a grant whose instance never ran was reported past its time")

	pool[db.Name] = db
	r.saw(db)
	require.Equal(t, []string{"shop/prod/api", "shop/prod/db"}, r.held())
}

// A function with an instance here is reported by its handle, as a service is,
// placement asking nothing first: a caller placement advises then reaches a worker
// where it is hot. Two revisions of one function are one handle.
func TestAWorkloadWithAnInstanceIsReported(t *testing.T) {
	pool := warm{}
	r := newRunning(pool, time.Now)
	require.Empty(t, r.held())

	old := invoke.Spec{Name: "shop/prod/function/checkout", Project: "shop", Environment: "prod", Kind: specs.KindFunction, Revision: "r1"}
	current := old
	current.Revision = "r2"
	pool["old"], pool["current"] = old, current
	require.Equal(t, []string{"shop/prod/checkout"}, r.held())

	delete(pool, "old")
	delete(pool, "current")
	require.Empty(t, r.held(), "a function reaped was still reported")
}

// unstartable is a tier that starts nothing, so a call that reaches it says so.
type unstartable struct{}

var errUnstartable = errors.New("this tier starts nothing")

func (unstartable) Name() string { return "fake" }

func (unstartable) Start(context.Context, invoke.Spec) (invoke.Instance, error) {
	return nil, errUnstartable
}

// A service's first instance on a node is placement's to grant; anything else, or a
// service already running here, is not asked about.
func TestAServicesFirstInstanceAsksPlacement(t *testing.T) {
	ctx := t.Context()
	pool, err := invoke.NewPool(invoke.WithRuntime(unstartable{}))
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	placement := &asked{}
	r := newRunning(pool, time.Now)
	p := provisioned{Pool: pool, placement: placement, running: r}
	db := serviceSpec("db", "r1")

	_, err = p.Conn(ctx, db, "pg")
	require.ErrorIs(t, err, ErrRefused)
	require.ErrorContains(t, err, "shop/prod/db: no room")
	for name, call := range map[string]func() error{
		"do":        func() error { _, err := p.Do(ctx, db, &invoke.Request{}); return err },
		"transform": func() error { _, err := p.Transform(ctx, db, &invoke.Request{}); return err },
		"direct":    func() error { _, err := p.Direct(ctx, db, &invoke.Connection{}, nil); return err },
		"authorize": func() error { _, err := p.Authorize(ctx, db, &invoke.Connection{}); return err },
		"route":     func() error { _, err := p.Route(ctx, db, &invoke.Request{}); return err },
	} {
		require.ErrorIs(t, call(), ErrRefused, name)
	}

	placement.allowed = true
	_, err = p.Do(ctx, db, &invoke.Request{})
	require.ErrorIs(t, err, errUnstartable, "a granted service did not reach the pool")
	require.Equal(t, []string{"shop/prod/db"}, r.held(), "a grant was not reported")

	placement.err = errors.New("placement is out")
	_, err = p.Do(ctx, serviceSpec("api", "r1"), &invoke.Request{})
	require.ErrorIs(t, err, errUnstartable, "a placement that could not be asked held the request up")

	fn := invoke.Spec{Runtime: "fake", Name: "shop/prod/function/f", Kind: specs.KindFunction, Revision: "r1"}
	calls := len(placement.of)
	for name, call := range map[string]func() error{
		"do":        func() error { _, err := p.Do(ctx, fn, &invoke.Request{}); return err },
		"transform": func() error { _, err := p.Transform(ctx, fn, &invoke.Request{}); return err },
		"direct":    func() error { _, err := p.Direct(ctx, fn, &invoke.Connection{}, nil); return err },
		"authorize": func() error { _, err := p.Authorize(ctx, fn, &invoke.Connection{}); return err },
		"route":     func() error { _, err := p.Route(ctx, fn, &invoke.Request{}); return err },
		"conn":      func() error { _, err := p.Conn(ctx, fn, "http"); return err },
	} {
		require.ErrorIs(t, call(), errUnstartable, name)
	}
	require.Equal(t, calls, len(placement.of), "a function was asked about")
	require.Equal(t, "worker shop/prod/db", placement.of[0], "placement was not asked about the service's handle")
}

// electing is placement answering its first asks Unavailable, as one whose store has
// no leader yet does, and the rest as asked.
type electing struct {
	asked
	unsure int
}

func (e *electing) Provision(ctx context.Context, service, resource string) (bool, string, error) {
	allowed, reason, err := e.asked.Provision(ctx, service, resource)
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.of) <= e.unsure {
		return false, "", connect.NewError(connect.CodeUnavailable, errors.New("placement: no leader yet"))
	}
	return allowed, reason, err
}

func (e *electing) asks() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.of)
}

// A PLACEMENT THAT ANSWERS UNAVAILABLE IS ASKED AGAIN while a service's first instance
// waits for its permission: it was reached, and its answer is one to ask again, so it
// is not a placement that cannot be asked. One that stays unavailable holds the
// request up no longer than the wait.
func TestAServicesFirstInstanceAsksAgainAPlacementThatIsUnavailable(t *testing.T) {
	ctx := t.Context()
	pool, err := invoke.NewPool(invoke.WithRuntime(unstartable{}))
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })

	placement := &electing{unsure: 2}
	p := provisioned{Pool: pool, placement: placement, running: newRunning(pool, time.Now)}
	_, err = p.Conn(ctx, serviceSpec("db", "r1"), "pg")
	require.ErrorIs(t, err, ErrRefused, "an unavailable placement was taken as one that cannot be asked")
	require.Equal(t, 3, placement.asks())

	placement = &electing{unsure: 1 << 20}
	p = provisioned{Pool: pool, placement: placement, running: newRunning(pool, time.Now)}
	_, err = p.Do(ctx, serviceSpec("api", "r1"), &invoke.Request{})
	require.ErrorIs(t, err, errUnstartable, "a placement that stayed unavailable held the request up")
	require.Greater(t, placement.asks(), 1)
}

// held is the services a worker holds.
type held struct {
	services []engine.Scaled
	err      error
}

func (h held) Services(context.Context) []engine.Scaled { return h.services }

func (h held) Resolve(_ context.Context, t engine.Target) (invoke.Spec, error) {
	if h.err != nil {
		return invoke.Spec{}, h.err
	}
	return serviceSpec(t.Name, "r1"), nil
}

// standingPool records what stands.
type standingPool struct {
	mu    sync.Mutex
	up    map[string]bool
	err   error
	stood int
}

func (p *standingPool) Stand(_ context.Context, spec invoke.Spec) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.up[spec.Name] = true
	p.stood++
	return nil
}

func (p *standingPool) Sit(spec invoke.Spec) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.up, spec.Name)
}

// carriers is placement saying which services this node carries.
type carriers struct {
	carry map[string]bool
	err   error
}

func (c *carriers) Carrying(_ context.Context, _, resource string, _ libp2ppeer.ID) (bool, error) {
	return c.carry[resource], c.err
}

// A worker keeps an instance of each service with a floor that placement has it
// carry, lets go of one it no longer does, and keeps what it has while placement
// cannot be asked.
func TestAWorkerStandsWhatPlacementHasItCarry(t *testing.T) {
	ctx := t.Context()
	db := engine.Scaled{Target: engine.Target{Project: "shop", Environment: "prod", Kind: specs.KindService, Name: "db"}, Handle: "shop/prod/db", Min: 1}
	cache := engine.Scaled{Target: engine.Target{Project: "shop", Environment: "prod", Kind: specs.KindService, Name: "cache"}, Handle: "shop/prod/cache", Min: 1}
	lazy := engine.Scaled{Target: engine.Target{Project: "shop", Environment: "prod", Kind: specs.KindService, Name: "lazy"}, Handle: "shop/prod/lazy", Min: 0}
	pool := &standingPool{up: map[string]bool{}}
	placement := &carriers{carry: map[string]bool{"shop/prod/db": true, "shop/prod/lazy": true}}
	s := &standing{services: held{services: []engine.Scaled{db, cache, lazy}}, pool: pool, carrier: placement, provisioner: &asked{allowed: true}, running: newRunning(warm{}, time.Now)}

	s.step(ctx)
	require.Equal(t, map[string]bool{"shop/prod/service/db": true}, pool.up, "only a carried service with a floor stands")

	placement.err = errors.New("placement is out")
	s.step(ctx)
	require.True(t, pool.up["shop/prod/service/db"], "a service stopped standing while placement could not be asked")

	placement.err = nil
	placement.carry = map[string]bool{"shop/prod/cache": true}
	s.step(ctx)
	require.Equal(t, map[string]bool{"shop/prod/service/cache": true}, pool.up, "standing did not move with placement")

	pool.err = errors.New("no image")
	placement.carry["shop/prod/db"] = true
	s.step(ctx)
	require.False(t, pool.up["shop/prod/service/db"])

	pool.err = nil
	s.services = held{services: []engine.Scaled{db}, err: errors.New("deployment gone")}
	s.step(ctx)
	require.Empty(t, pool.up, "a service that cannot be resolved stood")
}

// A new revision of a standing service stands in place of the old one.
func TestANewRevisionStandsInPlaceOfTheOld(t *testing.T) {
	pool := &standingPool{up: map[string]bool{}}
	s := &standing{pool: pool, provisioner: &asked{allowed: true}, running: newRunning(warm{}, time.Now), stood: map[string]invoke.Spec{"shop/prod/db": serviceSpec("old", "r0")},
		services: held{services: []engine.Scaled{{Target: engine.Target{Name: "db"}, Handle: "shop/prod/db", Min: 1}}},
		carrier:  &carriers{carry: map[string]bool{"shop/prod/db": true}}}
	pool.up["shop/prod/service/old"] = true
	s.step(t.Context())
	require.Equal(t, map[string]bool{"shop/prod/service/db": true}, pool.up)
}

// A service placement says to carry stands only once it grants it: another node
// may already hold the service at its ceiling.
func TestAServiceStandsOnlyOnPlacementsGrant(t *testing.T) {
	ctx := t.Context()
	db := engine.Scaled{Target: engine.Target{Name: "db"}, Handle: "shop/prod/db", Min: 1}
	pool := &standingPool{up: map[string]bool{}}
	grant := &asked{}
	s := &standing{services: held{services: []engine.Scaled{db}}, pool: pool, provisioner: grant,
		carrier: &carriers{carry: map[string]bool{"shop/prod/db": true}}, running: newRunning(warm{}, time.Now)}

	s.step(ctx)
	require.Empty(t, pool.up, "a service stood without placement's grant")
	require.Equal(t, []string{"worker shop/prod/db"}, grant.of)

	grant.err = errors.New("placement is out")
	s.step(ctx)
	require.Empty(t, pool.up, "a service stood while placement could not be asked")

	grant.err, grant.allowed = nil, true
	s.step(ctx)
	require.True(t, pool.up["shop/prod/service/db"])
	s.step(ctx)
	require.Len(t, grant.of, 3, "a service already standing was asked about again")
}

// A stateless service's first instance here asks placement nothing, as a function's
// does, whether for a request or to carry it, and whatever placement would answer.
func TestAStatelessServiceStartsWithoutAsking(t *testing.T) {
	ctx := t.Context()
	pool, err := invoke.NewPool(invoke.WithRuntime(unstartable{}))
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	placement := &asked{}
	p := provisioned{Pool: pool, placement: placement, running: newRunning(pool, time.Now)}
	api := statelessSpec("api", "r1")
	for name, call := range map[string]func() error{
		"do":        func() error { _, err := p.Do(ctx, api, &invoke.Request{}); return err },
		"transform": func() error { _, err := p.Transform(ctx, api, &invoke.Request{}); return err },
		"direct":    func() error { _, err := p.Direct(ctx, api, &invoke.Connection{}, nil); return err },
		"authorize": func() error { _, err := p.Authorize(ctx, api, &invoke.Connection{}); return err },
		"route":     func() error { _, err := p.Route(ctx, api, &invoke.Request{}); return err },
		"conn":      func() error { _, err := p.Conn(ctx, api, "http"); return err },
	} {
		require.ErrorIs(t, call(), errUnstartable, name)
	}
	require.Empty(t, placement.of, "a stateless service asked placement before it started")

	stand := &standingPool{up: map[string]bool{}}
	svc := engine.Scaled{Target: engine.Target{Name: "api"}, Handle: "shop/prod/api", Min: 1, Stateless: true}
	s := &standing{services: held{services: []engine.Scaled{svc}}, pool: stand, provisioner: placement,
		carrier: &carriers{carry: map[string]bool{"shop/prod/api": true}}, running: newRunning(warm{}, time.Now)}
	s.step(ctx)
	require.True(t, stand.up["shop/prod/service/api"], "a carried stateless service waited for a grant")
	require.Empty(t, placement.of, "a stateless service asked placement before it stood")
}

// Placement's collector has a node release a stateless service: every instance of it
// here goes, under every revision. A stateful one is kept, warm or granted, and a
// service never run here releases nothing.
func TestOnlyAStatelessServiceIsReleased(t *testing.T) {
	pool := warm{}
	r := newRunning(pool, time.Now)
	old, current, other := statelessSpec("api", "r1"), statelessSpec("api", "r2"), statelessSpec("cart", "r1")
	pool["old"], pool["current"], pool["other"] = old, current, other

	require.NoError(t, r.release("shop/prod/api"))
	require.Equal(t, warm{"other": other}, pool, "the release reached past the service it named, or left some of it")
	require.Equal(t, []string{"shop/prod/cart"}, r.held())
	require.NoError(t, r.release("shop/prod/never"), "a service never run here released something")

	db := serviceSpec("db", "r1")
	pool["db"] = db
	require.ErrorIs(t, r.release("shop/prod/db"), placements.ErrKept)
	require.Contains(t, pool, "db", "a stateful service's instance was let go")

	queue := serviceSpec("queue", "r1")
	r.grant(queue)
	require.ErrorIs(t, r.release("shop/prod/queue"), placements.ErrKept, "a stateful service granted here was released")
	require.Contains(t, r.held(), "shop/prod/queue")
}
