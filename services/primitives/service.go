package primitives

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	pkgcache "github.com/taubyte/tau/pkg/cache"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/primitives/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

var logger = log.Logger("tau.v2.primitives")

// Service is the consensus this node holds, the declarations it reads
// primitives out of, and the host it answers on.
type server struct {
	h       service.Host
	section Config
	host    host.Host
	declare *declarations

	// others is the other primitives nodes, a write forwarded to the one leading it.
	others *client.Client

	// handling is how many calls it is answering now, for placement.
	handling atomic.Int64

	// groups is how this service's consensus group is opened: the instance's.
	groups raft.Groups
	stores Records

	records *records
	work    *work
	caches  *caches

	// crons is the clock. It fires through the workers discovery finds, and with none
	// it runs no clock; task hands a minute's window to the node placement advises.
	// See cron.go.
	crons     *crons
	workloads *workersOn
	task      func(context.Context, time.Time, time.Time) error

	// deliveries is every fire still being invoked, so Close waits for them. The loop is
	// waited out first (cycling): an Add racing the drained Wait panics.
	deliveries sync.WaitGroup

	// cycling is closed once the clock's loop has returned, so Close can stop
	// the only thing that adds to deliveries before it waits on them.
	cycling chan struct{}

	// working is this service's lifetime, cancelled only by Close. Fires run under it,
	// not the tasking request's context, bounded by their own claim deadlines.
	working context.Context

	now   func() time.Time
	sweep time.Duration
	dead  retention

	// forming is closed once the group has opened or failed, so "not yet" is told from
	// "not ever" without waiting. The group forms off the request path, since raft.New
	// blocks up to its 30s bootstrap timeout looking for peers.
	formMu  sync.Mutex
	forming chan struct{}
	cluster raft.Cluster
	formErr error

	// advice is placement, which this service reports itself to and which advises
	// the node a minute's window goes to.
	advice *placements.Client

	// owned is what this service opened, closed after it.
	owned []io.Closer

	startMu   sync.Mutex
	server    *rpc.Server
	stopSweep context.CancelFunc
	closeOnce sync.Once
	closeErr  error
	closed    atomic.Bool
}

// option injects what this service is built from.
type option func(*options) error

type options struct {
	groups raft.Groups
	stores Records

	now   func() time.Time
	sweep time.Duration
	dead  retention
}

// withConsensus is how this node opens the group its primitives run in.
// Required: both of this kind's types are decisions about who writes next, and
// a node that cannot hold an election can serve neither.
func withConsensus(groups raft.Groups) option {
	return func(o *options) error {
		if groups == nil {
			return ErrNoConsensus
		}
		o.groups = groups
		return nil
	}
}

// Records opens one of this service's replicated stores by name.
type Records func(name string) (kvdb.Instance, error)

// withRecords is where a log's records live. Required: raft orders, the replicated
// store carries the bytes.
func withRecords(open Records) option {
	return func(o *options) error {
		if open == nil {
			return ErrNoRecords
		}
		o.stores = open
		return nil
	}
}

// withSweep is how often this node runs the lifecycle pass. Zero means
// DefaultSweep.
func withSweep(d time.Duration) option {
	return func(o *options) error {
		if d < 0 {
			return fmt.Errorf("primitives: a sweep of %s", d)
		}
		o.sweep = d
		return nil
	}
}

// withDeadLetterRetention bounds what a dead letter keeps. An operator setting, since
// the vocabulary has no author word for it yet; see DefaultDeadLetterRetention.
func withDeadLetterRetention(age time.Duration, size int64) option {
	return func(o *options) error {
		if age < 0 || size < 0 {
			return fmt.Errorf("primitives: a dead letter kept for %s or %d bytes", age, size)
		}
		o.dead = retention{age: age, size: size}
		return nil
	}
}

func withClock(now func() time.Time) option {
	return func(o *options) error {
		if now == nil {
			return errors.New("primitives: a nil clock")
		}
		o.now = now
		return nil
	}
}

// New makes the primitives service on its node.
func New(h service.Host) (Service, error) {
	var cfg Config
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	return &server{h: h, section: cfg}, nil
}

// build is a service on h from its own parts alone, as the tests compose one.
func build(h service.Host, opts ...option) (*server, error) {
	s := &server{h: h}
	if err := s.assemble(h, opts...); err != nil {
		return nil, err
	}
	return s, nil
}

// assemble validates and allocates, its parts its own and what it reaches built from
// h: the manifests in h's region, the workers it fires through, and placement, which
// advises the node a minute's window is handed to. It binds nothing and opens nothing —
// no listener until serve and no consensus group until then either.
func (s *server) assemble(h service.Host, opts ...option) error {
	if h == nil {
		return ErrNoHost
	}

	o := options{dead: DefaultDeadLetterRetention}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return fmt.Errorf("primitives: option: %w", err)
		}
	}
	switch {
	case o.groups == nil:
		return ErrNoConsensus
	case o.stores == nil:
		return ErrNoRecords
	}

	views := manifests.New(h.Peer()).Views(h.Region())
	projects, err := manifests.NewCache(views, specs.Load)
	if err != nil {
		views.Close()
		return err
	}
	workers, err := worker.New(h.Peer())
	if err != nil {
		views.Close()
		return err
	}
	advice := placements.New(h.Peer())
	others := client.New(h.Peer())
	tasking := rpc.Reach(rpc.RetryOf(h.Peer()),
		func(ctx context.Context) (libp2ppeer.ID, error) { return clockFor(ctx, h, advice) },
		func(p libp2ppeer.ID) (Clocks, error) { return clocksAt(others, p) })
	s.owned = append(s.owned, views, workers, advice, tasking, others)
	s.others = others
	s.advice = advice

	sweep := o.sweep
	if sweep == 0 {
		sweep = DefaultSweep
	}
	now := o.now
	if now == nil {
		now = time.Now
	}

	s.host = h.Peer().Host()
	s.declare = &declarations{projects: projects}
	s.groups, s.stores = o.groups, o.stores
	s.now, s.sweep, s.dead = now, sweep, o.dead
	s.workloads = &workersOn{node: h.Peer(), placed: workers}
	s.task = func(ctx context.Context, since, upto time.Time) error {
		to, err := tasking.Now(ctx)
		if err != nil {
			return err
		}
		return to.CronTask(ctx, since, upto)
	}
	s.records = &records{service: s}
	s.work = &work{service: s}
	s.caches = &caches{service: s, copies: pkgcache.NewCopies()}
	s.crons = &crons{service: s}
	return nil
}

// serve listens, begins forming the consensus group, and runs the lifecycle
// pass. Calling it twice, or after Close, is an error rather than a second
// listener leaking or a silent no-op.
func (s *server) serve(ctx context.Context) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()

	if s.closed.Load() {
		return ErrClosed
	}
	if s.server != nil {
		return errors.New("primitives: already started")
	}

	server, err := rpc.Listen(ctx, s.host, Protocol, s.mount())
	if err != nil {
		return fmt.Errorf("primitives: listening: %w", err)
	}
	s.server = server
	s.form()

	// THE CACHES' COPIES are linked over pubsub for as long as this service runs. A
	// node with no pubsub holds only caches the leader alone keeps, and refuses the
	// others by name for a node that can.
	links, err := pkgcache.Linked(context.WithoutCancel(ctx), s.h.Peer(), Protocol, s.caches.copies)
	if err != nil {
		logger.Errorf("linking cache copies: %v", err)
	} else {
		s.caches.link(links)
	}

	// THE PASS RUNS FOR AS LONG AS THIS SERVICE DOES, not for as long as the
	// caller's context: a Start whose ctx ends when the caller returns would
	// leave a node that serves and never expires anything.
	sweepCtx, stopSweep := context.WithCancel(context.WithoutCancel(ctx))
	s.stopSweep = stopSweep
	s.working = sweepCtx

	cycling := make(chan struct{})
	s.cycling = cycling
	go func() {
		defer close(cycling)
		s.run(sweepCtx)
	}()

	return nil
}

// form opens the consensus group, once, in the background.
func (s *server) form() {
	s.formMu.Lock()
	if s.forming != nil {
		s.formMu.Unlock()
		return
	}
	forming := make(chan struct{})
	s.forming = forming
	s.formMu.Unlock()

	go func() {
		defer close(forming)

		cluster, err := s.groups.Group(namespace)

		s.formMu.Lock()
		s.cluster, s.formErr = cluster, err
		if err != nil {
			s.formErr = fmt.Errorf("primitives: opening %s: %w", namespace, err)
		}
		s.formMu.Unlock()
	}()
}

// consensus is the group this node's primitives live in, or why there is not
// one yet. IT NEVER BLOCKS.
func (s *server) consensus() (raft.Cluster, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}

	s.formMu.Lock()
	forming, cluster, err := s.forming, s.cluster, s.formErr
	s.formMu.Unlock()

	if forming == nil {
		// Nothing has begun forming, which means this service was never
		// started. It is the same instruction as "not yet" and a different
		// fact; both are a caller that should be somewhere else.
		return nil, ErrForming
	}
	select {
	case <-forming:
	default:
		return nil, ErrForming
	}

	if err != nil {
		return nil, err
	}
	if cluster == nil {
		return nil, ErrClosed
	}
	return cluster, nil
}

// Formed is closed once the consensus group has opened or failed; nil on a service
// never started. The group forms off the request path, so a composer needs this to
// tell "not yet" from "not ever".
func (s *server) Formed() <-chan struct{} {
	s.formMu.Lock()
	defer s.formMu.Unlock()
	return s.forming
}

func (s *server) WaitForLeader(ctx context.Context) error {
	forming := s.Formed()
	if forming == nil {
		return ErrForming
	}
	select {
	case <-forming:
	case <-ctx.Done():
		return ctx.Err()
	}
	cluster, err := s.consensus()
	if err != nil {
		return err
	}
	return cluster.WaitForLeader(ctx)
}

// writable refuses a write on a node that is not the one that may make it, with
// the leader's name on the refusal.
func (s *server) writable(cluster raft.Cluster) error {
	if cluster.IsLeader() {
		return nil
	}
	return s.notLeading(cluster)
}

// leaderFor is the node to make a write on that this one was refused, when the refusal
// names one: a write is the writer's, and a caller reaches a namespace through
// whichever node holding it it found. A write that has come maxHops nodes, or one
// naming this node, is refused where it is.
func (s *server) leaderFor(ctx context.Context, refused error) (*client.Remote, bool) {
	var nl NotLeading
	if !errors.As(refused, &nl) || nl.Leader == "" || client.HopsOf(ctx) >= maxHops {
		return nil, false
	}
	id, err := libp2ppeer.Decode(nl.Leader)
	if err != nil || id == s.host.ID() {
		return nil, false
	}
	c, err := s.others.At(id)
	if err != nil {
		return nil, false
	}
	return c, true
}

// onLeader makes a write this node was refused on the node the refusal names, once.
// It answers false when there is nobody to try, and when the write never reached
// them, so the caller keeps the refusal, which names who may write.
func (s *server) onLeader(ctx context.Context, refused error, write func(*client.Remote) error) (bool, error) {
	c, ok := s.leaderFor(ctx, refused)
	if !ok {
		return false, nil
	}
	defer c.Close()
	logger.Debugf("sending on a write refused here: %v", refused)
	err := write(c)
	if rpc.Unreached(err) {
		return false, nil
	}
	return true, err
}

// notLeading is the refusal with whoever does lead named on it.
//
// A LEADER THAT CANNOT BE READ IS AN UNNAMED ONE AND NOT AN ERROR OF ITS OWN.
// The fact the caller acts on is that this node may not write; which node may
// is the part that helps, and its absence must not turn a retryable refusal
// into something that reads like a broken cluster.
func (s *server) notLeading(cluster raft.Cluster) error {
	leader, err := cluster.Leader()
	if err != nil {
		return NotLeading{}
	}
	return NotLeading{Leader: leader.String()}
}

// declared resolves one resource to what its author wrote, refusing what this
// service cannot serve before what the caller asked for.
//
// want is the type the CALL implies — `queue` for a send, `log` for an append —
// and empty for a call that works on either.
func (s *server) declared(ctx context.Context, at address, want string) (declared, error) {
	if s.closed.Load() {
		return declared{}, ErrClosed
	}
	d, err := s.declare.of(ctx, at)
	if err != nil {
		return declared{}, err
	}
	if err := d.serves(want); err != nil {
		return declared{}, err
	}
	return d, nil
}

// The six operations below are the whole of what a call does, and both arms (compute
// tier and wire handler) call them. A caller cannot tell which arm answered it, so
// the arms must share the implementation, not merely agree.

func (s *server) send(ctx context.Context, at address, id string, data []byte) error {
	d, err := s.declared(ctx, at, queueType)
	if err != nil {
		return err
	}
	return s.work.send(d, id, data)
}

// claim hands items out exclusively. An empty answer is not a refusal: the
// queue may still hold items that are delayed, backing off, or claimed by
// somebody else.
func (s *server) claim(ctx context.Context, at address, max int) ([]Delivery, error) {
	d, err := s.declared(ctx, at, queueType)
	if err != nil {
		return nil, err
	}
	return s.work.claim(d, max)
}

func (s *server) settle(ctx context.Context, at address, delivery Delivery, done bool) error {
	d, err := s.declared(ctx, at, queueType)
	if err != nil {
		return err
	}
	return s.work.settle(d, delivery, done)
}

func (s *server) depth(ctx context.Context, at address) (Depth, error) {
	d, err := s.declared(ctx, at, queueType)
	if err != nil {
		return Depth{}, err
	}
	return s.work.depth(d)
}

func (s *server) appendRecord(ctx context.Context, at address, data []byte) (string, error) {
	d, err := s.declared(ctx, at, logType)
	if err != nil {
		return "", err
	}
	return s.records.append(ctx, d.spec, data)
}

func (s *server) readRecords(ctx context.Context, at address, after string, limit uint32) ([]wasmtier.Record, error) {
	d, err := s.declared(ctx, at, logType)
	if err != nil {
		return nil, err
	}
	return s.records.read(ctx, d.spec, after, limit)
}

func (s *server) clock() time.Time { return s.now() }

// lifetime is how long work this service started on its own behalf may run.
//
// A SERVICE THAT WAS NEVER STARTED HAS NO LIFETIME AND NOT A DEAD ONE. Nothing
// reaches this before Start — [server.consensus] refuses first — and a
// cancelled context here would be a fire that ends before it begins rather than
// a call that is told to come back.
func (s *server) lifetime() context.Context {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.working == nil {
		return context.Background()
	}
	return s.working
}

// Close stops serving, ends the lifecycle pass and releases the group.
//
// IT WAITS FOR THE GROUP TO FINISH FORMING. Tearing one down mid-bootstrap
// leaves the goroutine writing into a closed store. The queues themselves hold
// no state — everything is in the store, which is what lets a process die
// mid-claim and the claim expire.
func (s *server) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)

		s.startMu.Lock()
		server := s.server
		s.server = nil
		stop := s.stopSweep
		s.stopSweep = nil
		cycling := s.cycling
		s.cycling = nil
		s.startMu.Unlock()

		if stop != nil {
			stop()
		}

		// THE LOOP GOES BEFORE THE FIRES IT HANDS OUT. It is the only thing
		// that adds to the WaitGroup below, and a turn already inside a cycle
		// when the cancel landed goes on to claim one more — an Add racing the
		// Wait that drained it, which the runtime answers with a panic rather
		// than a leaked goroutine.
		if cycling != nil {
			<-cycling
		}

		// THE FIRES IN FLIGHT ARE WAITED OUT, for the reason the forming group
		// below is: a goroutine still settling a claim while the group is torn
		// down is a write into a store that is going away.
		s.deliveries.Wait()

		if server != nil {
			s.closeErr = server.Close()
		}

		s.formMu.Lock()
		forming := s.forming
		s.formMu.Unlock()
		if forming != nil {
			<-forming
		}

		s.formMu.Lock()
		cluster := s.cluster
		s.cluster = nil
		s.formMu.Unlock()

		if s.records != nil {
			s.closeErr = errors.Join(s.closeErr, s.records.Close())
		}
		if s.caches != nil {
			s.caches.close()
		}
		if cluster != nil {
			s.closeErr = errors.Join(s.closeErr, cluster.Close())
		}
		for _, c := range s.owned {
			s.closeErr = errors.Join(s.closeErr, c.Close())
		}
	})
	return s.closeErr
}
