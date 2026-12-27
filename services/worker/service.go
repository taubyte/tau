// Package worker is the worker service as a node runs it: the tiers its workloads run on,
// built from what the node holds and the services it reaches; the backings each
// capability a workload declares is served through; and the loops that deliver a
// queue's items, a stream's messages and a volume's checkpoints.
//
// It serves the worker's protocol, which the services that need a worker find by
// discovery wherever it runs: a workload run, who may attach to one instance of a
// store or pass a route's guard, the clock's workloads, and a package's files. What
// it runs workloads with is its engine.
package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/bus"
	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/containers/gc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/warp"
	"github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
	database "github.com/taubyte/tau/services/database/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	primitivesService "github.com/taubyte/tau/services/primitives/client"
	registry "github.com/taubyte/tau/services/registry/client"
	storage "github.com/taubyte/tau/services/storage/client"
	vault "github.com/taubyte/tau/services/vault/client"
	"github.com/taubyte/tau/services/worker/admit"
	"github.com/taubyte/tau/services/worker/cache"
	"github.com/taubyte/tau/services/worker/client"
	"github.com/taubyte/tau/services/worker/engine"
	"github.com/taubyte/tau/services/worker/objects"
	"github.com/taubyte/tau/services/worker/primitive"
	"github.com/taubyte/tau/services/worker/stream"
	"github.com/taubyte/tau/services/worker/volume"
)

var logger = logging.Logger("tau.worker")

// Name is what a node's config runs the worker under.
var Name = engine.Descriptor.Name

// Service is the worker and everything a node builds for it.
type Service struct {
	host      service.Host
	cfg       engine.Config
	budget    int64
	root      string
	cloud     string
	container containers.Declared

	dbs    service.Databases
	region *cm.Settings
	// given and lookup stand in, in this package's tests, for a tier the section
	// cannot build and for where a revision's artifacts are kept (artifacts.go).
	given  []invoke.Runtime
	lookup engine.Artifacts
	// claims is how often the node's own dispatcher looks for work, claimEvery when
	// zero: a test driving the dispatcher's cycles itself sets it past its own end.
	claims time.Duration

	store     *storage.Client
	artifacts *registry.Client
	index     *registry.Index
	views     *manifests.Views
	sends     *primitivesService.Client
	workers   *client.Client
	placement *placements.Client
	bus       *bus.Handle
	vault     *vault.Client

	worker        *engine.Service
	files         *packageFiles
	decider       decides
	disks         *volume.Volumes
	admit         *admit.Admissions
	subscriptions *stream.Subscriptions
	syncs         *primitive.Backing
	pool          *invoke.Pool
	running       *running
	runtimes      []invoke.Runtime

	// daemon is the one the container tier runs on, or, in this package's tests,
	// one standing in for it; sweeper removes the images of builds from it that no
	// deployment held here runs any more.
	daemon  gc.Backend
	sweeper *gc.Collector

	// closers are everything opened, in order; Close walks them backwards. Openers on
	// the request path add to it, so it is guarded by closersMu.
	closersMu sync.Mutex
	closers   []io.Closer

	loopsStop      context.CancelFunc
	reportDone     chan struct{}
	standDone      chan struct{}
	dispatchDone   chan struct{}
	subscribeDone  chan struct{}
	checkpointDone chan struct{}
	sweepDone      chan struct{}
	closeOnce      sync.Once
	closeErr       error
}

var _ service.Service = (*Service)(nil)

// New makes the worker on its node from its section.
func New(h service.Host) (*Service, error) {
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	budget := cfg.FilesBudget
	switch {
	case budget == 0:
		budget = DefaultFilesBudget
	case budget < 0:
		return nil, fmt.Errorf("worker: %d bytes: a files budget of nothing unpacks nothing", budget)
	}
	return &Service{host: h, cfg: cfg.Config, budget: budget, container: cfg.Container, root: h.Root(), cloud: h.Cloud()}, nil
}

// hostConfig is what the worker reads off its node: its own section and the
// machine's container tier.
type hostConfig struct {
	engine.Config `yaml:",inline"`
	Container     containers.Declared `yaml:"container,omitempty"`
	// FilesBudget bounds the bytes of package files this worker keeps unpacked on
	// disk at once. Default DefaultFilesBudget.
	FilesBudget int64 `yaml:"filesBudget,omitempty"`
}

// ErrNoDatabases is a node that shares no databases with what it runs.
var ErrNoDatabases = errors.New("worker: its node shares no databases")

func (n *Service) Descriptor() service.Descriptor { return engine.Descriptor }

// Start builds the worker's tiers from its section and starts serving: the databases
// and consensus groups the node shares, its bus, and the manifests, storage,
// secrets, primitives and database services reached through their clients. Then it
// delivers what its deployments' queues and streams hold, and checkpoints the
// volumes it mounts, until it closes.
func (n *Service) Start(ctx context.Context) error {
	h := n.host
	dbs, ok := service.Get[service.Databases](h)
	if !ok {
		return ErrNoDatabases
	}
	n.dbs = dbs
	n.region = cm.New(h.Peer()).Settings()
	n.closers = append(n.closers, n.region)
	// THE NODE'S ONE BUS: a workload's publish and a browser's attach reach the same
	// topic, and a second join of it would be a second mesh.
	if h.Peer().Messaging() != nil {
		n.bus = bus.On(h.Peer(), h.Cloud())
		n.closers = append(n.closers, n.bus)
	}

	n.store = storage.New(h.Peer())
	n.artifacts = registry.New(h.Peer())
	n.index = n.artifacts.Index()
	n.views = manifests.New(h.Peer()).Views(h.Region())
	n.vault = vault.New(h.Peer())
	n.placement = placements.New(h.Peer())
	n.closers = append(n.closers, n.store, n.artifacts, n.index, n.views, n.vault, n.placement)
	n.openPrimitivesReach()

	if err := n.open(); err != nil {
		return err
	}
	// THE WORKER'S PROTOCOL is its engine's workloads, this node's admissions, and the
	// files of the packages a gateway's routes serve.
	n.files = &packageFiles{projects: n.worker, artifacts: n.Artifacts(), assets: n.artifacts, unpacked: newUnpacked(n.budget)}
	n.closers = append(n.closers, n.files.unpacked)
	serving, err := engine.Serve(ctx, n.host.Peer().Host(), answers{Service: n.worker, admit: n.admit, views: n.views, files: n.files})
	if err != nil {
		return err
	}
	n.closers = append(n.closers, serving)
	h.Serve(engine.Protocol, n)

	// THE SWEEP keeps a node's disk from filling with the images of old builds: one
	// the container tier loaded goes once it is older than the sweep's age and no
	// deployment this worker holds runs it.
	if n.daemon != nil {
		if n.sweeper, err = n.imageSweep(n.daemon); err != nil {
			return err
		}
	}

	// THE LOOPS OUTLIVE THE CALL THAT STARTED THEM, so they take a context of their
	// own that Close cancels.
	loopCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	n.loopsStop = stop
	n.reportDone = make(chan struct{})
	go n.report(loopCtx, n.reportDone)
	n.standDone = make(chan struct{})
	go n.stand(loopCtx, n.standDone)
	n.dispatchDone = make(chan struct{})
	go (&dispatcher{node: n}).loop(loopCtx, n.dispatchDone)
	if n.subscriptions != nil {
		n.subscribeDone = make(chan struct{})
		go n.subscribe(loopCtx, n.subscribeDone)
	}
	// THE CHECKPOINTS, which is what makes a volume survive its node: each one and
	// its pointer go to the storage service, which ANY node may write, since a
	// volume is mounted wherever placement put the workload and not on a leader.
	if n.disks != nil {
		n.checkpointDone = make(chan struct{})
		go func() {
			defer close(n.checkpointDone)
			n.disks.Run(loopCtx, checkpointTick)
		}()
	}
	if n.sweeper != nil {
		n.sweepDone = make(chan struct{})
		go func() {
			defer close(n.sweepDone)
			n.sweeper.Run(loopCtx)
		}()
	}
	return nil
}

// open builds the tiers, the pool and the worker over them. Anything opened is
// recorded as it is opened, so a failure half way closes what it made.
func (n *Service) open() error {
	tiers := append([]invoke.Runtime(nil), n.given...)

	// THE BACKINGS ARE BUILT WHETHER OR NOT A WASM TIER USES THEM, because the
	// dispatcher reads the queue one from its own goroutine and a field created later
	// would be a field written while it is being read. They open nothing until
	// something reaches one.
	syncs, err := n.syncBacking()
	if err != nil {
		return err
	}

	// THE CONTAINER TIER IS THE MACHINE'S DAEMON, built when the node's container
	// section names one.
	if n.container.Any() {
		disks, err := n.disksOrNil()
		if err != nil {
			return err
		}
		tier, daemon, err := containerTier(n.container, disks, n.vault, n.artifacts)
		if err != nil {
			return err
		}
		tiers = append(tiers, tier)
		n.daemon = daemon
	}

	publisher, err := n.streamPublisher()
	if err != nil {
		return err
	}
	// EVERY DATABASE MODEL IS THE DATABASE SERVICE'S, reached over its protocol: the
	// worker opens no engine, no store and no group of its own.
	databases := database.New(n.host.Peer())
	n.closers = append(n.closers, databases)

	buckets, err := objects.New(n.store)
	if err != nil {
		return err
	}
	stores, err := cache.New(syncs)
	if err != nil {
		return err
	}

	// INFERENCE IS ALWAYS OFFERED, even on a node that resolves no secret: a model
	// served by something needing no credential — ollama on this machine — is a
	// legitimate resource, and refusing to start a workload that reaches one would
	// make the credential the thing that decides whether inference exists.
	infer, err := n.inference()
	if err != nil {
		return err
	}

	// WHO MAY OPEN ONE INSTANCE OF A STORE THAT HOLDS MANY. It invokes the validator
	// the target named, which is why it is here and not in the tier: the tier runs
	// one workload and cannot reach another.
	admits, err := n.admissions()
	if err != nil {
		return err
	}

	// THE PEER THIS WORKER RUNS ON, for `taubyte:workload/identity`: the name the
	// swarm knows it by, or a log line naming it cannot be followed to a machine.
	self := n.host.Peer().Host().ID().String()

	backed := capabilities{
		Caches:         stores,
		streams:        publisher,
		SQL:            databases,
		KVs:            databases,
		DocumentStores: databases,
		VectorStores:   databases,
		// The `sync` kind goes through the primitives service with no local fallback,
		// which would be two queues that cannot see each other.
		Queues:      syncs,
		Logs:        syncs,
		Buckets:     buckets,
		Admitter:    admits,
		Channels:    &channels{node: n},
		Authorizers: &authorizers{node: n},
		Secrets:     n.vault,
		Inferences:  infer,
	}
	if n.bus != nil {
		backed.bus = n.bus.Bus
	}
	options := []wasm.Option{
		wasm.WithMode(wasm.Mode(n.cfg.Engines.Wasm)),
		wasm.WithOutput(workloadLog),
		// THE SAME REPORT THE CONTAINER TIER MAKES: the composer hands every tier a
		// grant for every kind so it can say what it cannot do.
		wasm.WithWarn(func(format string, args ...any) { logger.Warnf(format, args...) }),
		wasm.WithNode(self),
	}
	component, err := wasm.New(n.artifacts, backed, options...)
	if err != nil {
		return err
	}
	n.closers = append(n.closers, closerFunc(func() { component.Close() }))

	// KEPT, because a guard is run through it: an authorizer is a second world
	// instantiated from the same tier. See authorizer.go.
	n.decider = component

	// A JS function reaches what is written as a host module, the vault so far, and
	// the tier warns for each other capability a workload declares rather than
	// refusing it.
	script, err := warp.New(n.artifacts, n.vault,
		warp.WithMode(warp.Mode(n.cfg.Engines.JS)),
		warp.WithOutput(workloadLog),
		warp.WithWarn(func(format string, args ...any) { logger.Warnf(format, args...) }))
	if err != nil {
		return err
	}

	tiers = appendUnnamed(tiers, component, script)
	pool, err := invoke.NewPool(invoke.WithRuntime(tiers...))
	if err != nil {
		return err
	}
	n.pool, n.runtimes = pool, tiers
	n.running = newRunning(pool, n.host.Now)
	n.closers = append(n.closers, closerFunc(func() { pool.Close() }))

	svc, err := engine.New(n.host.Peer().Host(), n.cfg,
		engine.WithManifests(n.views),
		engine.WithPool(provisioned{Pool: pool, placement: n.placement, running: n.running}),
		engine.WithArtifacts(n.Artifacts()),
		engine.WithClock(n.host.Now))
	if err != nil {
		return err
	}
	n.worker = svc
	n.closers = append(n.closers, svc)

	// WHERE A REQUEST GOES is placement's advice; this node's own worker is reached
	// as any other, through its protocol.
	workers, err := client.New(n.host.Peer())
	if err != nil {
		return err
	}
	n.workers = workers
	n.closers = append(n.closers, workers)
	return nil
}

// answers is the worker's protocol as this node answers it: its engine's workloads,
// who may attach to an instance of a store or pass a route's guard, its region's
// crons, and its packages' files.
type answers struct {
	*engine.Service
	admit *admit.Admissions
	views *manifests.Views
	files *packageFiles
}

var (
	_ engine.Admits = answers{}
	_ engine.Crons  = answers{}
	_ engine.Files  = answers{}
)

func (a answers) Files(ctx context.Context, at engine.Target, serving site.Serving, method, path string) (*invoke.Response, error) {
	return a.files.Files(ctx, at, serving, method, path)
}

func (a answers) AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error {
	return a.admit.AdmitInstance(ctx, handle, settings, instance)
}

func (a answers) AdmitRequest(ctx context.Context, at engine.Target, req *invoke.Request) (*invoke.Admission, error) {
	return a.admit.AdmitRequest(ctx, at, req)
}

// Crons is every cron in the deployments placed in this node's region, which a
// primitives node fires: every one manifests assigns here, touched or not.
func (a answers) Crons(ctx context.Context) ([]engine.Schedule, error) {
	assigned, err := a.views.Assigned(ctx)
	if err != nil {
		return nil, err
	}
	deployments := make([]manifests.Deployment, 0, len(assigned))
	for _, d := range assigned {
		deployments = append(deployments, manifests.Deployment{Project: d.Project, Environment: d.Environment})
	}
	return a.Service.SchedulesOf(ctx, deployments), nil
}

// Worker is the worker this node runs, nil before it starts.
func (n *Service) Worker() *engine.Service { return n.worker }

// Placements is the deployments this node's worker holds, as placement names them.
func (n *Service) Placements() []string {
	if n.worker == nil {
		return nil
	}
	return n.worker.Placements()
}

// Instances is the workloads this node holds a live instance of, by the handle
// placement knows each by, sorted. For operators and tests.
func (n *Service) Instances() []string {
	if n.pool == nil {
		return nil
	}
	held := n.pool.Held(nil)
	out := make([]string, 0, len(held))
	for _, spec := range held {
		out = append(out, engine.HandleOf(spec))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// At and Resolve are what the worker holds: a deployment's compiled project, and what
// one of its resources runs.
func (n *Service) At(ctx context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error) {
	return n.worker.At(ctx, at)
}

func (n *Service) Resolve(ctx context.Context, t engine.Target) (invoke.Spec, error) {
	return n.worker.Resolve(ctx, t)
}

// AdmitInstance and AdmitRequest are who may attach to one instance of a store that
// holds many, and what a route's guard lets a request do: one decision for a workload
// and a browser alike.
func (n *Service) AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error {
	return n.admit.AdmitInstance(ctx, handle, settings, instance)
}

func (n *Service) AdmitRequest(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Admission, error) {
	return n.admit.AdmitRequest(ctx, at, req)
}

// Schedules and Fire are the worker as the primitives clock fires through it.
// Tiers is what this worker's pool can run.
func (n *Service) Tiers() []invoke.Runtime { return n.runtimes }

// QueueDepth is what one declared queue holds: items waiting and claimed. For
// operators and tests; it reads local state without a barrier. `ok` is false for an
// undeclared handle, an unreachable service or an unformed group alike.
func (n *Service) QueueDepth(handle string) (ready, claimed int, ok bool) {
	if n.syncs == nil {
		return 0, 0, false
	}
	depth, err := n.syncs.Depth(context.Background(), invoke.Grant{Handle: handle})
	if err != nil {
		return 0, 0, false
	}
	return int(depth.Ready), int(depth.Claimed), true
}

// Close stops the loops and waits for them, then closes everything opened, in the
// reverse of the order it was opened. It is idempotent.
func (n *Service) Close() error {
	n.closeOnce.Do(func() {
		if n.loopsStop != nil {
			n.loopsStop()
			for _, done := range []chan struct{}{n.reportDone, n.standDone, n.dispatchDone, n.subscribeDone, n.checkpointDone, n.sweepDone} {
				if done != nil {
					<-done
				}
			}
		}
		if n.sends != nil {
			n.sends.Close()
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

// addCloser records something to close with the worker. It is safe from any
// goroutine: a cache's store and a database's are opened on the first request that
// needs one.
func (n *Service) addCloser(c io.Closer) {
	n.closersMu.Lock()
	n.closers = append(n.closers, c)
	n.closersMu.Unlock()
}

type closerFunc func()

func (f closerFunc) Close() error { f(); return nil }

// appendUnnamed adds every tier whose name nothing already answers for.
func appendUnnamed(have []invoke.Runtime, add ...invoke.Runtime) []invoke.Runtime {
	named := make(map[string]bool, len(have))
	for _, rt := range have {
		named[rt.Name()] = true
	}
	for _, rt := range add {
		if named[rt.Name()] {
			continue
		}
		named[rt.Name()] = true
		have = append(have, rt)
	}
	return have
}

// workloadLog is where one workload's own output goes. Both streams go to the same
// place, and the level is the difference: a guest that writes to stderr is saying
// something went wrong.
func workloadLog(spec invoke.Spec) (stdout, stderr io.Writer) {
	return logLine(func(line string) { logger.Infof("%s: %s", spec.Name, line) }),
		logLine(func(line string) { logger.Warnf("%s: %s", spec.Name, line) })
}

// logLine turns a stream of bytes into whole lines, since a guest's writes follow its
// buffer flushes.
func logLine(emit func(string)) io.Writer {
	return &lineWriter{emit: emit}
}

type lineWriter struct {
	mu      sync.Mutex
	partial []byte
	emit    func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.partial = append(w.partial, p...)
	for {
		at := bytes.IndexByte(w.partial, '\n')
		if at < 0 {
			return len(p), nil
		}
		line := strings.TrimRight(string(w.partial[:at]), "\r")
		w.partial = w.partial[at+1:]
		if line != "" {
			w.emit(line)
		}
	}
}

// shared is the node's database called name, keeping the worker's T.
func (n *Service) shared(name string) (kvdb.Instance, error) {
	return n.dbs.Database(name, cm.Retention{Source: n.region, Service: Name})
}
