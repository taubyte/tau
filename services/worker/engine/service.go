// Package engine is how the worker runs code:
//
//	a request names a resource     (project, environment, scope, kind, name)
//	  -> manifests says what that environment currently runs
//	    -> the compiled project says what that resource declares about itself
//	      -> pkg/invoke runs it on the tier the config selected
//
// Every runtime value comes from step three; memory, timeout, concurrency and
// environment are PerEnv. Pooling is pkg/invoke's. A worker cannot publish and
// cannot invent an artifact (see Artifacts in resolve.go).
package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/taubyte/tau/services/placement"

	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/manifests"
)

// Service is a worker.
type Service struct {
	host host.Host
	cfg  Config

	// handling is how many requests it is running now, for placement.
	handling atomic.Int64

	manifests Manifests
	pool      Pool

	// artifacts and secrets are optional. Absent, the resources that need them
	// are refused by name rather than run without them.
	artifacts Artifacts
	secrets   Secrets

	// meter is where this service says what it accounted for. Nil is the
	// ordinary case; see meter.go.
	meter Meter

	// now is this service's clock, so a test that moves time moves what an
	// invocation is billed for.
	now func() time.Time

	projects *manifests.Cache[*specs.Project]
	// resolutions is what targets resolve to under each deployment's current object.
	resolutions resolutions
	// subscriptions is a *subscriptions per manifests.Deployment (subscribe.go).
	subscriptions sync.Map

	serverOptions []rpc.ServerOption

	startMu sync.Mutex
	// serving is the worker's protocol answered on its host: its calls, and its
	// workloads' streams (stream.go).
	serving   *Serving
	closeOnce sync.Once
	closeErr  error
	closed    atomic.Bool
}

// WithArtifacts resolves what a built resource currently runs. Optional: a
// resource whose source is an image or a component needs nothing here.
func WithArtifacts(a Artifacts) Option {
	return func(o *options) error {
		if a == nil {
			return errors.New("worker: a nil artifact resolver")
		}
		o.artifacts = a
		return nil
	}
}

// WithSecrets resolves a secret a run-time variable refers to. Optional: a
// resource with no secret variables needs nothing here.
func WithSecrets(s Secrets) Option {
	return func(o *options) error {
		if s == nil {
			return errors.New("worker: a nil secret resolver")
		}
		o.secrets = s
		return nil
	}
}

// WithServerOptions passes p2p/rpc.ServerOption values through to rpc.Listen.
func WithServerOptions(opts ...rpc.ServerOption) Option {
	return func(o *options) error {
		o.serverOptions = append(o.serverOptions, opts...)
		return nil
	}
}

// New validates and allocates. It binds nothing and starts nothing.
func New(h host.Host, cfg Config, opts ...Option) (*Service, error) {
	if h == nil {
		return nil, ErrNoHost
	}

	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}

	var o options
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, fmt.Errorf("worker: option: %w", err)
		}
	}
	if o.manifests == nil {
		return nil, ErrNoManifests
	}
	if o.pool == nil {
		return nil, ErrNoPool
	}
	projects, err := manifests.NewCache(o.manifests, specs.Load, manifests.WithMax(cfg.MaxProjects))
	if err != nil {
		return nil, err
	}

	now := o.now
	if now == nil {
		now = time.Now
	}

	return &Service{
		host:          h,
		cfg:           cfg,
		manifests:     o.manifests,
		pool:          o.pool,
		artifacts:     o.artifacts,
		secrets:       o.secrets,
		meter:         o.meter,
		now:           now,
		projects:      projects,
		serverOptions: o.serverOptions,
	}, nil
}

// Invoke resolves a target and runs one request against it.
func (s *Service) Invoke(ctx context.Context, t Target, req *invoke.Request) (*invoke.Response, error) {
	s.handling.Add(1)
	defer s.handling.Add(-1)
	// The clock starts at the resolve, so a cold start is billed.
	started := s.now()

	spec, err := s.Resolve(ctx, t)
	if err != nil {
		s.emit(ctx, accounted(t, "", 0, OpRefuse, s.now().Sub(started)))
		return nil, err
	}

	// An mcp runs no engine and is answered here.
	if t.Kind == mcpKind {
		res, err := s.serveMCP(ctx, t, spec, req)
		if err != nil {
			s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
			return nil, err
		}
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpInvoke, s.now().Sub(started)))
		return res, nil
	}

	res, err := s.pool.Do(ctx, spec, req)
	if err != nil {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, err
	}

	s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpInvoke, s.now().Sub(started)))
	return res, nil
}

// Transform runs one request through a transformer and answers with what it decided.
// Metered as an invocation, since it runs somebody's code on a pooled instance.
// Refuses a function that is not a transformer at the resolve.
func (s *Service) Transform(ctx context.Context, t Target, req *invoke.Request) (*invoke.Outcome, error) {
	s.handling.Add(1)
	defer s.handling.Add(-1)
	started := s.now()

	spec, err := s.Resolve(ctx, t)
	if err != nil {
		s.emit(ctx, accounted(t, "", 0, OpRefuse, s.now().Sub(started)))
		return nil, err
	}
	if world := spec.Settings[wasm.SettingImplements]; world != wasm.WorldGatewayTransformer {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, fmt.Errorf("%w: %s implements %q rather than a transformer", ErrNoTarget, t.Name, world)
	}

	out, err := s.pool.Transform(ctx, spec, req)
	if err != nil {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, err
	}

	s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpInvoke, s.now().Sub(started)))
	return out, nil
}

// Route asks a router where one request should go, metered and world-checked as
// Transform is.
func (s *Service) Route(ctx context.Context, t Target, req *invoke.Request) (*invoke.Routing, error) {
	s.handling.Add(1)
	defer s.handling.Add(-1)
	started := s.now()

	spec, err := s.Resolve(ctx, t)
	if err != nil {
		s.emit(ctx, accounted(t, "", 0, OpRefuse, s.now().Sub(started)))
		return nil, err
	}
	if world := spec.Settings[wasm.SettingImplements]; world != wasm.WorldGatewayRouter {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, fmt.Errorf("%w: %s implements %q rather than a router", ErrNoTarget, t.Name, world)
	}

	out, err := s.pool.Route(ctx, spec, req)
	if err != nil {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, err
	}

	s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpInvoke, s.now().Sub(started)))
	return out, nil
}

// Direct asks a proxy router where one connection should go, metered and
// world-checked per decision.
func (s *Service) Direct(ctx context.Context, t Target, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	s.handling.Add(1)
	defer s.handling.Add(-1)
	started := s.now()

	spec, err := s.Resolve(ctx, t)
	if err != nil {
		s.emit(ctx, accounted(t, "", 0, OpRefuse, s.now().Sub(started)))
		return nil, err
	}
	if world := spec.Settings[wasm.SettingImplements]; world != wasm.WorldProxyRouter {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, fmt.Errorf("%w: %s implements %q rather than a proxy router", ErrNoTarget, t.Name, world)
	}

	out, err := s.pool.Direct(ctx, spec, conn, peeked)
	if err != nil {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, err
	}

	s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpInvoke, s.now().Sub(started)))
	return out, nil
}

// Shape runs one chunk of a connection through a proxy transformer, metered per
// chunk.
func (s *Service) Shape(ctx context.Context, t Target, stream *invoke.Stream) (*invoke.Shaping, error) {
	s.handling.Add(1)
	defer s.handling.Add(-1)
	started := s.now()

	spec, err := s.Resolve(ctx, t)
	if err != nil {
		s.emit(ctx, accounted(t, "", 0, OpRefuse, s.now().Sub(started)))
		return nil, err
	}
	if world := spec.Settings[wasm.SettingImplements]; world != wasm.WorldProxyTransformer {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, fmt.Errorf("%w: %s implements %q rather than a proxy transformer", ErrNoTarget, t.Name, world)
	}

	out, err := s.pool.Shape(ctx, spec, stream)
	if err != nil {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, err
	}

	s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpInvoke, s.now().Sub(started)))
	return out, nil
}

// Lookup asks a zone's resolver about one name, metered per question.
func (s *Service) Lookup(ctx context.Context, t Target, q invoke.Question) (*invoke.Resolution, error) {
	s.handling.Add(1)
	defer s.handling.Add(-1)
	started := s.now()

	spec, err := s.Resolve(ctx, t)
	if err != nil {
		s.emit(ctx, accounted(t, "", 0, OpRefuse, s.now().Sub(started)))
		return nil, err
	}
	if world := spec.Settings[wasm.SettingImplements]; world != wasm.WorldDNSResolver {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, fmt.Errorf("%w: %s implements %q rather than a dns resolver", ErrNoTarget, t.Name, world)
	}

	out, err := s.pool.Resolve(ctx, spec, q)
	if err != nil {
		s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpRefuse, s.now().Sub(started)))
		return nil, err
	}

	s.emit(ctx, accounted(t, spec.Revision, spec.Memory, OpInvoke, s.now().Sub(started)))
	return out, nil
}

// Start listens and serves. Calling it twice, or after Close, is an error.
func (s *Service) Start(ctx context.Context) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()

	if s.closed.Load() {
		return errors.New("worker: closed")
	}
	if s.serving != nil {
		return errors.New("worker: already started")
	}

	serving, err := Serve(ctx, s.host, s, s.serverOptions...)
	if err != nil {
		return err
	}
	s.serving = serving
	return nil
}

// Close is idempotent and stops serving. It does not close the pool, which is shared
// by the node and was handed in.
func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.startMu.Lock()
		if s.serving != nil {
			s.closeErr = s.serving.Close()
		}
		s.startMu.Unlock()
	})
	return s.closeErr
}

// Loaded is how many compiled projects are held.
func (s *Service) Loaded() int { return s.projects.Held() }

// Placements is what this worker holds as the placement service names it: a
// deployment per compiled project, sorted.
func (s *Service) Placements() []string {
	held := s.projects.Deployments()
	out := make([]string, 0, len(held))
	for _, at := range held {
		out = append(out, placement.Deployment(at.Project, at.Environment))
	}
	sort.Strings(out)
	return out
}

// Handling is how many requests this worker is running now.
func (s *Service) Handling() uint64 { return uint64(max(0, s.handling.Load())) }

// Room is this worker's own estimate of its free capacity, between 0 and 1: the
// share of the compiled projects it may hold that it does not hold yet.
func (s *Service) Room() float64 {
	return min(1, max(0, 1-float64(s.Loaded())/float64(s.cfg.MaxProjects)))
}
