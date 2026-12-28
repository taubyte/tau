package jobs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// A schedule runs a race's transitions one at a time in a synctest bubble, and
// parks each at the points where another can overtake it: as it begins, at each
// call to a builder, once a builder has answered a cancel, as its build ends, and
// after each read of the job records made outside a section. A cancel's answer is
// a point because what the builder did with it decides another transition's
// builder call, and the section that follows it can be overtaken there. Between
// two points a transition runs sections, which
// jobLock makes atomic on a node, queue calls, which the queue's own lock makes
// atomic, and work on its own state; so the orders of the points are every
// interleaving there is, but for two sections of one transition with no point
// between them, which run as one (each race says why that is safe). No point is
// inside a section: whatever overtook it would wait on jobLock, a mutex, and
// synctest cannot tell a goroutine waiting on a mutex from one still running.
type schedule struct {
	choose *explorer

	mu      sync.Mutex
	parked  []*stall
	running int
	// driving is from the first transition's start to the end of drive: the
	// test's own reads and calls, before and after, are not points.
	driving bool
	// order is every point released, in order.
	order []string
	// build is where the build got to, empty if it never began.
	build buildState

	// net is the network the race's nodes are on, and faults what it had made when
	// the race began. A race the network made a fault in is not the order it was
	// meant to be: diverged is its points having left that order's, and intact is
	// the race having run with neither.
	net      *network
	faults   uint64
	diverged bool
	intact   bool
}

// settles is how long the network takes to carry what is in flight between two
// points: a stream's opening held back and a link's latency on each message. Before
// each pick the bubble's clock runs this long, so which points are parked is the
// race's doing and not the network's. It is short beside the service's own bounds
// on a call, ApplyTimeout the least of them, so a race's picks do not outlast them.
const settles = 250 * time.Millisecond

// blocked is how long a transition may wait at no point before it is taken to be
// blocked there.
const blocked = time.Minute

// carried is whether the race ran on a network that made no fault in it.
func (s *schedule) carried() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.net == nil || s.intact
}

// struck is whether the network has made a fault since the race began.
func (s *schedule) struck() bool {
	return s.net != nil && s.net.faulted() != s.faults
}

type buildState string

const (
	buildRunning  buildState = "running"
	buildFinished buildState = "finished"
	buildStopped  buildState = "stopped"
)

// stall is a goroutine parked at a point until the schedule releases it.
type stall struct {
	at      string
	release chan struct{}
}

// transition is the context key naming the transition a call is made for, so a
// point says whose it is.
type transition struct{}

func named(ctx context.Context) string {
	if name, ok := ctx.Value(transition{}).(string); ok {
		return name
	}
	return "?"
}

// start runs body as the transition name once the schedule lets it begin.
func (s *schedule) start(name string, body func(ctx context.Context)) {
	s.mu.Lock()
	s.running++
	s.driving = true
	s.mu.Unlock()

	ctx := context.WithValue(context.Background(), transition{}, name)
	go func() {
		defer s.ended()
		s.wait(name + " begins")
		body(ctx)
	}()
}

func (s *schedule) ended() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running--
}

// wait parks the calling goroutine at the point at until the schedule releases it.
func (s *schedule) wait(at string) {
	if t := s.park(at); t != nil {
		<-t.release
	}
}

// park is a stall at the point at, or nil while the schedule is not driving.
func (s *schedule) park(at string) *stall {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.driving {
		return nil
	}
	t := &stall{at: at, release: make(chan struct{})}
	s.parked = append(s.parked, t)
	return t
}

func (s *schedule) unpark(t *stall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.parked = slices.DeleteFunc(s.parked, func(p *stall) bool { return p == t })
}

// drive releases one parked point at a time, the one the explorer picks, until
// every transition has ended and nothing is parked. A race whose points leave its
// order's because the network made a fault runs on to its end, each pick the first.
func (s *schedule) drive(t *testing.T) {
	t.Helper()
	var waited time.Duration
	for {
		time.Sleep(settles)
		synctest.Wait()

		s.mu.Lock()
		parked, inFlight := slices.Clone(s.parked), s.running
		s.mu.Unlock()
		if len(parked) == 0 {
			if inFlight == 0 {
				break
			}
			waited += settles
			require.Less(t, waited, blocked, "a transition is blocked at no point, after %s", s)
			continue
		}
		waited = 0

		slices.SortFunc(parked, func(a, b *stall) int { return strings.Compare(a.at, b.at) })
		points := make([]string, len(parked))
		for i, p := range parked {
			points[i] = p.at
		}
		require.Len(t, slices.Compact(slices.Clone(points)), len(points),
			"two goroutines are parked at one point, so an order cannot tell them apart: %v", points)

		i := 0
		if !s.diverged {
			var err error
			if i, err = s.choose.pick(points); err != nil {
				require.True(t, s.struck(), "%v", err)
				s.diverged, i = true, 0
			}
		}
		next := parked[i]
		s.unpark(next)
		s.mu.Lock()
		s.order = append(s.order, next.at)
		s.mu.Unlock()
		close(next.release)
	}

	struck := s.struck()
	s.mu.Lock()
	s.driving = false
	s.intact = !s.diverged && !struck
	s.mu.Unlock()
	t.Logf("order: %s", s)
	if !s.carried() {
		t.Logf("the network made a fault in this order: it is run again")
	}
}

// before is whether the point a was released ahead of the point b, both having
// been released.
func (s *schedule) before(t *testing.T, a, b string) bool {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	i, j := slices.Index(s.order, a), slices.Index(s.order, b)
	require.True(t, i >= 0 && j >= 0, "the order released %q and %q: %v", a, b, s.order)
	return i < j
}

func (s *schedule) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.order, " → ")
}

// over puts the schedule between h and what a race shares: the builders a node
// finds, the job records, and the build itself.
func (s *schedule) over(h *harness) {
	h.builders = scheduledBuilders{Builders: h.builders, s: s}
	h.records.gated(s)
	h.builder.run = s.run
	s.net, s.faults = h.net, h.net.faulted()
}

// read is a point when it is made outside a section.
func (s *schedule) read(key string) {
	if !jobLock.Held() {
		s.wait("read " + key)
	}
}

// wrote is no point: every write is in a section.
func (s *schedule) wrote([]string) {}

// another is a second plm node beside h's, as a cluster of more than one has: the
// same queue store, the same job records, a server of its own. Both lead, as two
// nodes can for the moment leadership moves, so each one's queue writes land. Its
// reads and its builder calls are points named for it.
func (s *schedule) another(t *testing.T, h *harness, node string) *server {
	t.Helper()
	records := &fakeRecords{Instance: h.records.Instance}
	records.gated(nodeReads{s: s, node: node})
	other, _, err := h.net.server(t, Config{}, withStore(h.store), withRecords(records), withClock(h.clock.now))
	require.NoError(t, err)
	t.Cleanup(func() { other.Close() })
	other.builders = scheduledBuilders{Builders: other.builders, s: s}
	return other
}

// nodeReads is another node's reads of the job records, each one made outside a
// section a point named for that node.
type nodeReads struct {
	s    *schedule
	node string
}

func (r nodeReads) read(key string) {
	if !jobLock.Held() {
		r.s.wait(r.node + " reads " + key)
	}
}

func (nodeReads) wrote([]string) {}

// run is the build. It ends when the schedule lets it finish, unless its run is
// stopped first, in which case it waits its turn to answer.
func (s *schedule) run(ctx context.Context, _ builderclient.Work, _ builderclient.Output) error {
	s.reached(buildRunning)
	done := s.park("the build finishes")
	if done == nil {
		s.reached(buildFinished)
		return nil
	}
	select {
	case <-done.release:
		s.reached(buildFinished)
		return nil
	case <-ctx.Done():
		s.unpark(done)
		s.wait("the build stops")
		s.reached(buildStopped)
		return ctx.Err()
	}
}

func (s *schedule) reached(b buildState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.build = b
}

func (s *schedule) built() buildState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.build
}

// builder is b with every call a point, named for the transition that made it.
func (s *schedule) builder(b builderclient.Builder) builderclient.Builder {
	return scheduled{Builder: b, s: s}
}

type scheduled struct {
	builderclient.Builder
	s *schedule
}

func (b scheduled) Plan(ctx context.Context, w builderclient.Work) (*builderv1.Planned, error) {
	b.s.wait(named(ctx) + " plans")
	return b.Builder.Plan(ctx, w)
}

func (b scheduled) Build(ctx context.Context, w builderclient.Work) (*builderv1.Built, error) {
	b.s.wait(named(ctx) + " builds")
	return b.Builder.Build(ctx, w)
}

func (b scheduled) Cancel(ctx context.Context, run *builderv1.Run) error {
	b.s.wait(fmt.Sprintf("%s stops attempt %d", named(ctx), run.GetAttempt()))
	err := b.Builder.Cancel(ctx, run)
	b.s.wait(fmt.Sprintf("%s is answered for attempt %d", named(ctx), run.GetAttempt()))
	return err
}

func (b scheduled) Seal(ctx context.Context, sealing *builderv1.Sealing) (*builderv1.Sealed, error) {
	b.s.wait(named(ctx) + " seals")
	return b.Builder.Seal(ctx, sealing)
}

// scheduledBuilders is the builders a node finds, each one scheduled.
type scheduledBuilders struct {
	Builders
	s *schedule
}

func (b scheduledBuilders) At(id peer.ID) (builderclient.Builder, error) {
	found, err := b.Builders.At(id)
	if err != nil {
		return nil, err
	}
	return b.s.builder(found), nil
}

// explorer picks every order there is, one run at a time, depth first: a run
// replays the one before up to its deepest pick with an option left, takes the
// next option there, and the first one from then on.
type explorer struct {
	replay []picked
	made   []picked
}

// picked is one pick: the points there were and which went next.
type picked struct {
	points []string
	took   int
}

func (e *explorer) pick(points []string) (int, error) {
	took := 0
	if i := len(e.made); i < len(e.replay) {
		if !slices.Equal(e.replay[i].points, points) {
			return 0, fmt.Errorf("pick %d met %v where the run it replays met %v: the race is not deterministic", i, points, e.replay[i].points)
		}
		took = e.replay[i].took
	}
	e.made = append(e.made, picked{points: points, took: took})
	return took, nil
}

// next readies the run after this one, and is false once every order has run.
func (e *explorer) next() bool {
	for i := len(e.made) - 1; i >= 0; i-- {
		if e.made[i].took+1 < len(e.made[i].points) {
			e.replay = append(e.made[:i:i], picked{points: e.made[i].points, took: e.made[i].took + 1})
			e.made = nil
			return true
		}
	}
	return false
}

// everyOrder runs race once for each order of its schedule's points, each run in
// a bubble of its own, and is how many orders there were. An order the network
// made a fault in is run again, on a network of its own, until one runs intact.
func everyOrder(t *testing.T, race func(*testing.T, *schedule)) int {
	t.Helper()
	e := &explorer{}
	for n := 1; ; n++ {
		for again := 0; ; again++ {
			name := strconv.Itoa(n)
			if again > 0 {
				name = fmt.Sprintf("%d again %d", n, again)
			}
			s := &schedule{choose: e}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { race(t, s) })
			})
			if s.carried() {
				break
			}
			e.made = nil
		}
		if !e.next() {
			return n
		}
	}
}

// outcomes counts the orders that ended each way, so that a race whose points
// stopped being reached fails instead of passing in fewer orders.
type outcomes map[string]int

func (o outcomes) require(t *testing.T, each ...string) {
	t.Helper()
	for _, way := range each {
		require.NotZero(t, o[way], "no order ended %q: %v", way, o)
	}
}

// requireCancelOutcome is requireCancelKept, and a build the cancel raced stopped
// by it or never begun.
func requireCancelOutcome(t *testing.T, h *harness, s *schedule, id string, cancelErr error) {
	t.Helper()
	requireCancelKept(t, h, id, cancelErr)
	if cancelErr == nil {
		require.NotEqual(t, buildFinished, s.built(),
			"a cancel that answered nil must stop the build it raced or keep it from starting, not leave it to finish")
	}
}

// requireAnswered is err nil, one of the answers the race's contract gives, or one
// its caller sends again: all a race the network made a fault in promises of it.
func requireAnswered(t *testing.T, err error, contract ...error) {
	t.Helper()
	if err == nil || rpctest.SendAgain(err) {
		return
	}
	for _, c := range contract {
		if errors.Is(err, c) {
			return
		}
	}
	require.Fail(t, "an answer the race's contract does not give", "%v", err)
}

// requireCancelUnderFaults is what a cancel promises in a race the network made a
// fault in: one its caller sends again promises nothing, and any other answer what
// it promises on an intact network.
func requireCancelUnderFaults(t *testing.T, h *harness, s *schedule, id string, cancelErr error) {
	t.Helper()
	if rpctest.SendAgain(cancelErr) {
		return
	}
	requireCancelOutcome(t, h, s, id, cancelErr)
}
