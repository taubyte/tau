package primitives

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/linearizable"
	"github.com/taubyte/tau/pkg/raft"
	primitivesclient "github.com/taubyte/tau/services/primitives/client"
)

const (
	gauntletJobsID = "135e306c-64da-4261-a0bf-6254fcc7b34f"
	gauntletDeadID = "edece439-92d2-43fc-8b48-6cbc38f31c05"
	gauntletNextID = "480772c3-5372-46cc-9139-0b73cbb91de8"
)

// gauntletQueues is the project the queue gauntlet deploys: jobs, burying into a
// dead letter it declares, and next, which jobs' consumers hand their items on to.
func gauntletQueues(t testing.TB) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml": projectYAML,
		"/sync/jobs.yaml": "id: " + gauntletJobsID + "\nqueue:\n    consensus: raft\n    visibility_timeout: 1m\n    max_attempts: 3\n" +
			"    retry:\n        interval: 10s\n        factor: 2\n        ceiling: 30s\n    dead_letter: jobs-dead\n",
		"/sync/jobs-dead.yaml": "id: " + gauntletDeadID + "\nqueue:\n    consensus: raft\n    visibility_timeout: 1m\n    max_attempts: 2\n",
		"/sync/next.yaml": "id: " + gauntletNextID + "\nqueue:\n    consensus: raft\n    visibility_timeout: 1m\n    delay: 15s\n    max_attempts: 3\n" +
			"    retention:\n        size: 64B\n",
	})
}

// gauntletBudgets is gauntletQueues as the contract reads it. The dead letter's own
// dead letter is nobody's: what lands there is never seen again.
var gauntletBudgets = map[queueName]budget{
	jobsQueue: {visibility: time.Minute, interval: 10 * time.Second, factor: 2, ceiling: 30 * time.Second, attempts: 3, dead: deadQueue},
	deadQueue: {visibility: time.Minute, attempts: 2},
	nextQueue: {visibility: time.Minute, delay: 15 * time.Second, attempts: 3, size: 64},
}

var gauntletIDs = map[queueName]string{jobsQueue: gauntletJobsID, deadQueue: gauntletDeadID, nextQueue: gauntletNextID}

// queueArm is one way a caller reaches one node's queues: the node's own tier, or a
// stream to it.
type queueArm interface {
	Enqueue(ctx context.Context, to invoke.Grant, s Sending) error
	Claim(ctx context.Context, grant invoke.Grant, max int) ([]Delivery, error)
	Settle(ctx context.Context, grant invoke.Grant, delivery Delivery, done bool) error
	Close() error
}

func (p inProcess) Enqueue(ctx context.Context, to invoke.Grant, s Sending) error {
	return p.enqueue(ctx, to, s)
}

func (f fleet) queues(r *rand.Rand) (queueArm, error) {
	node := f.nodes[r.IntN(len(f.nodes))]
	if r.IntN(2) == 0 {
		return inProcess{node.Local()}, nil
	}
	return f.caller.At(node.host.ID())
}

// outcomeOf is what a caller can tell from a call's error.
func outcomeOf(err error) outcome {
	switch {
	case err == nil:
		return answered
	case errors.Is(err, ErrStaleDelivery):
		return stale
	case errors.Is(err, wasmtier.ErrNotFound):
		return notFound
	case errors.Is(err, ErrQueueFull):
		return full
	case rpc.Unreached(err):
		return unreached
	case errors.Is(err, ErrNotLeading):
		return declined
	}
	return unknown
}

// queueGauntlet is the callers' shared record of one run.
type queueGauntlet struct {
	t      *testing.T
	ctx    context.Context
	f      fleet
	h      linearizable.History[queueIn, queueOut]
	clock  *clock
	slack  time.Duration
	grants map[queueName]invoke.Grant
	seen   tally
	// lost is each error that left a call open, cut to its start.
	lost   tally
	made   atomic.Int64
	starts atomic.Int64

	mu sync.Mutex
	// open is every call that may have taken effect, until the round ends and raft
	// has settled whatever it still held of it.
	open     []linearizable.Call[queueIn, queueOut]
	mostOpen int
}

func (g *queueGauntlet) losing(o outcome, err error) {
	if o == unknown {
		msg := err.Error()
		g.lost.add(msg[:min(len(msg), 60)])
	}
}

func (g *queueGauntlet) answer(call linearizable.Call[queueIn, queueOut], out queueOut) {
	if out.outcome != unknown {
		call.Return(out)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.open = append(g.open, call)
}

// resend is a write carrying an id, sent again while its answer says to, of
// whichever node is picked then, as rpc.Retry.Repeat sends it with
// primitivesclient.Writes. Its pauses are shorter, and it gives up two seconds in,
// past the longest cut the partitioned profile makes. Sending again until an answer
// is what settles a call whose answer was lost: a push, ack or start sent again is
// answered from whether the lost one landed, and the worlds a check carries grow with
// each call left unsettled. Every attempt is a call; a start's each its own, since
// each that lands begins a run.
func (g *queueGauntlet) resend(r *rand.Rand, in queueIn, send func(queueArm) error) outcome {
	pause, until := 5*time.Millisecond, time.Now().Add(2*time.Second)
	for {
		via, err := g.f.queues(r)
		if err != nil {
			g.t.Errorf("no node to send to: %v", err)
			return declined
		}
		if in.call == startingRun {
			in.start = g.starts.Add(1)
		}
		call := g.h.Call(in)
		err = send(via)
		via.Close()
		o := outcomeOf(err)
		g.answer(call, queueOut{outcome: o})
		g.seen.add(callName(in.call) + " " + o.String())
		g.losing(o, err)
		if !(primitivesclient.Writes{}).Again(err) || time.Now().After(until) {
			return o
		}
		wait := time.NewTimer(pause)
		select {
		case <-g.ctx.Done():
			wait.Stop()
			return o
		case <-wait.C:
		}
		pause = min(2*pause, 100*time.Millisecond)
	}
}

func callName(c queueCall) string {
	return [...]string{"push", "start", "claim", "ack", "nack", "sweep", "tick"}[c]
}

func (g *queueGauntlet) send(r *rand.Rand, id, data string) outcome {
	in := queueIn{call: pushing, queue: jobsQueue, id: id, data: data}
	return g.resend(r, in, func(via queueArm) error {
		return via.Enqueue(g.ctx, g.grants[jobsQueue], Sending{ID: id, Data: []byte(data)})
	})
}

func (g *queueGauntlet) start(r *rand.Rand, id string, horizon time.Time) outcome {
	in := queueIn{call: startingRun, queue: jobsQueue, id: id, data: id, horizon: horizon.UnixNano()}
	return g.resend(r, in, func(via queueArm) error {
		return via.Enqueue(g.ctx, g.grants[jobsQueue], Sending{ID: id, Data: []byte(id), Horizon: horizon, Start: true})
	})
}

// handOn sends d on to next, as a consumer of jobs hands on its item: under its id
// and run, remembered past its ack until its horizon and the send slack.
func (g *queueGauntlet) handOn(r *rand.Rand, d Delivery) outcome {
	data := d.ID + "." + strconv.FormatUint(uint64(d.Attempt), 10)
	in := queueIn{call: pushing, queue: nextQueue, id: d.ID, run: d.Run, data: data, remember: d.Horizon.Add(g.slack).UnixNano()}
	return g.resend(r, in, func(via queueArm) error {
		return via.Enqueue(g.ctx, g.grants[nextQueue], primitivesclient.HandingOn(d, []byte(data)))
	})
}

func (g *queueGauntlet) settle(r *rand.Rand, q queueName, d Delivery, done bool) outcome {
	in := queueIn{call: acking, queue: q, id: d.ID, run: d.Run, token: d.Token}
	if !done {
		in.call = nacking
	}
	return g.resend(r, in, func(via queueArm) error { return via.Settle(g.ctx, g.grants[q], d, done) })
}

// claim asks q for one item, once: a claim carries no id, so a consumer asks again
// by claiming again.
func (g *queueGauntlet) claim(r *rand.Rand, q queueName) (Delivery, outcome) {
	via, err := g.f.queues(r)
	if err != nil {
		g.t.Errorf("no node to claim from: %v", err)
		return Delivery{}, declined
	}
	call := g.h.Call(queueIn{call: claiming, queue: q})
	got, err := via.Claim(g.ctx, g.grants[q], 1)
	via.Close()
	switch {
	case err != nil:
		o := outcomeOf(err)
		g.answer(call, queueOut{outcome: o})
		g.seen.add("claim " + o.String())
		g.losing(o, err)
		return Delivery{}, o
	case len(got) == 0:
		call.Return(queueOut{outcome: empty})
		g.seen.add("claim empty")
		return Delivery{}, empty
	}
	d := got[0]
	call.Return(queueOut{outcome: answered, got: delivered{
		id: d.ID, run: d.Run, data: string(d.Data), attempt: d.Attempt,
		deadline: d.Deadline.UnixNano(), horizon: d.Horizon.UnixNano(), token: d.Token,
	}})
	g.seen.add(fmt.Sprintf("claim %s attempt %d", q, d.Attempt))
	return d, answered
}

// tick moves the clock, a call on both keys spanning the move.
func (g *queueGauntlet) tick(d time.Duration) {
	to := g.clock.now().Add(d).UnixNano()
	jobs := g.h.Call(queueIn{call: ticking, queue: jobsQueue, to: to})
	next := g.h.Call(queueIn{call: ticking, queue: nextQueue, to: to})
	g.clock.advance(d)
	jobs.Return(queueOut{})
	next.Return(queueOut{})
}

// sweep is one node's lifecycle pass over each queue, which only a leader acts on
// and whose outcome nobody is told.
func (g *queueGauntlet) sweep(node *harness) {
	for _, q := range []queueName{jobsQueue, deadQueue, nextQueue} {
		call := g.h.Call(queueIn{call: sweeping, queue: q})
		node.retainQueue(g.ctx, Spec{Project: projectID, Environment: "prod", Type: queueType, Name: gauntletIDs[q]})
		g.answer(call, queueOut{outcome: unknown})
	}
}

// settleRound waits until no node answers a call, has raft commit one entry, which
// settles every entry it took before, and ends each call that may have landed.
func (g *queueGauntlet) settleRound(lag *lagging, group *electorate, nodes []*harness, faults faults) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		busy := false
		for _, node := range nodes {
			busy = busy || node.handling.Load() > 0
		}
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			g.t.Fatalf("a node is still answering a call 10s after its callers stopped")
		}
		time.Sleep(time.Millisecond)
	}

	lag.setFaults(&script{})
	group.mu.Lock()
	at := group.leading
	group.mu.Unlock()
	if err := group.batch(at, []raft.BatchOp{{Set: &raft.SetCommand{Key: "gauntlet/settled", Value: []byte{1}}}}, time.Second); err != nil {
		g.t.Fatalf("settling the round: %v", err)
	}
	lag.setFaults(faults)

	g.mu.Lock()
	open := g.open
	g.open = nil
	g.mostOpen = max(g.mostOpen, len(open))
	g.mu.Unlock()
	for _, call := range open {
		call.Return(queueOut{outcome: unknown})
	}
}

// keptDeliveries are the deliveries jobs' consumers hold past their deadline, shared
// so whoever the queue hands the item to again can have the old holder settle first.
type keptDeliveries struct {
	mu  sync.Mutex
	all []Delivery
}

func (k *keptDeliveries) keep(d Delivery) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.all = append(k.all, d)
}

// take takes a kept delivery whose deadline has passed at now.
func (k *keptDeliveries) take(now time.Time) (Delivery, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i, d := range k.all {
		if d.Deadline.Before(now) {
			k.all = slices.Delete(k.all, i, i+1)
			return d, true
		}
	}
	return Delivery{}, false
}

// before takes a kept delivery of the item d is a later delivery of.
func (k *keptDeliveries) before(d Delivery) (Delivery, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i, old := range k.all {
		if old.ID == d.ID && old.Run == d.Run && old.Token != d.Token {
			k.all = slices.Delete(k.all, i, i+1)
			return old, true
		}
	}
	return Delivery{}, false
}

// The round's callers: how many of each, and how many calls each makes. A round is
// short because every call that may have landed stays open until the round ends,
// and the orders a check must try grow with how many are open at once.
const (
	producers, sends       = 1, 1
	starters, startsEach   = 1, 1
	jobsConsumers, jobsOps = 2, 1
	deadConsumers, deadOps = 1, 1
	nextConsumers, nextOps = 1, 1
	roundOps               = producers*sends + starters*startsEach + jobsConsumers*jobsOps + deadConsumers*deadOps + nextConsumers*nextOps
	rounds                 = 70
)

// A QUEUE HANDS EACH ITEM TO ONE CONSUMER AT A TIME: producers sending ids again as
// a client does, a starter asking its runs again, consumers of jobs acking, nacking,
// keeping deliveries past their deadline, abandoning them and handing them on to
// next, consumers of the dead letter and of next, and the lifecycle pass, all
// through three nodes of one raft group whose lead moves on its own and at every
// fault raft can produce, while the clock moves past visibility timeouts, backoffs,
// delays, horizons and start windows. Every answer is explained by one order of the
// calls in some world the queue's contract allows, and once the clock has passed
// everything every queue is empty.
func TestGauntletAQueueHandsEachItemToOneConsumerAtATime(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("PRIMITIVES_SEED"); s != "" {
		parsed, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatalf("PRIMITIVES_SEED=%q: %v", s, err)
		}
		seed = parsed
	}
	t.Logf("seed %d: run again with PRIMITIVES_SEED=%d", seed, seed)

	const size = 3
	dice := rare{r: rand.New(rand.NewPCG(seed, 1))}
	lag := newLagging(dice)
	group := &electorate{lagging: lag, ids: make([]libp2ppeer.ID, size), draw: rand.New(rand.NewPCG(seed, 2))}

	n := newNetworkOf(t, gauntletQueues(t))
	hand := newClock()
	nodes := make([]*harness, 0, size)
	for at := range size {
		node := startingIn(t, n, &member{electorate: group, at: at}, withClock(hand.now))
		group.named(at, node.host.ID())
		nodes = append(nodes, node)
	}
	g := &queueGauntlet{
		t: t, ctx: t.Context(), clock: hand,
		f:      fleet{nodes: nodes, caller: primitivesclient.New(n.instance(t))},
		slack:  rpc.RetryOf(nodes[0].h.Peer()).Defaults().For,
		grants: map[queueName]invoke.Grant{},
	}
	for q, id := range gauntletIDs {
		g.grants[q] = grantFor(id)
	}
	g.tick(0)

	horizons := map[string]time.Time{}
	var sent []string
	kept := &keptDeliveries{}
	for round := range rounds {
		r := rand.New(rand.NewPCG(seed, uint64(100+round)))
		g.made.Store(0)
		var wg sync.WaitGroup
		step := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second}[r.IntN(3)]
		besideCalls := r.IntN(4) == 0
		if !besideCalls {
			g.tick(step)
		}

		// A delivery kept past its deadline is settled before the round's callers
		// start: whether a repair has moved it decides the answer, and a settle
		// racing a claim of the same item makes the orders a check must try grow
		// with every call beside them.
		if d, ok := kept.take(g.clock.now()); ok && r.IntN(2) == 0 {
			g.settle(r, jobsQueue, d, r.IntN(10) < 7)
		} else if ok {
			kept.keep(d)
		}

		for c := range producers {
			pr := rand.New(rand.NewPCG(r.Uint64(), r.Uint64()))
			mine := []string{}
			if c == 0 {
				mine = sent
			}
			wg.Go(func() {
				for i := range sends {
					id := fmt.Sprintf("p%d%d%d", round, c, i)
					if len(mine) > 0 && pr.IntN(10) < 3 {
						id = mine[pr.IntN(len(mine))]
					} else {
						mine = append(mine, id)
					}
					g.send(pr, id, fmt.Sprintf("%s.%d.%d", id, round, i))
					g.made.Add(1)
				}
				if c == 0 {
					sent = mine
				}
			})
		}

		// A start asks again inside its window with the horizon it began under, and
		// once that is near takes a later one: it never gives one the clock has passed.
		for range starters {
			sr := rand.New(rand.NewPCG(r.Uint64(), r.Uint64()))
			horizon := map[string]time.Time{}
			for _, id := range []string{"s0", "s1"} {
				at := horizons[id]
				if !at.After(hand.now().Add(90 * time.Second)) {
					at = hand.now().Add(3 * time.Minute)
				}
				horizon[id], horizons[id] = at, at
			}
			wg.Go(func() {
				for range startsEach {
					id := []string{"s0", "s1"}[sr.IntN(2)]
					g.start(sr, id, horizon[id])
					g.made.Add(1)
				}
			})
		}

		for range jobsConsumers {
			cr := rand.New(rand.NewPCG(r.Uint64(), r.Uint64()))
			wg.Go(func() {
				// When an item kept past its deadline comes back to anybody, its old
				// holder settles first: a delivery the queue handed out again.
				for range jobsOps {
					d, o := g.claim(cr, jobsQueue)
					if o == answered {
						if old, ok := kept.before(d); ok {
							g.settle(cr, jobsQueue, old, cr.IntN(2) == 0)
						}
						switch roll := cr.IntN(100); {
						case roll < 40:
							g.settle(cr, jobsQueue, d, true)
						case roll < 55:
							g.handOn(cr, d)
							g.settle(cr, jobsQueue, d, true)
						case roll < 65:
							// Handed on, then gone before its ack: it comes back, and is
							// handed on again.
							g.handOn(cr, d)
						case roll < 75:
							g.settle(cr, jobsQueue, d, false)
						case roll < 85:
							kept.keep(d)
						}
					}
					g.made.Add(1)
				}
			})
		}

		for range deadConsumers {
			cr := rand.New(rand.NewPCG(r.Uint64(), r.Uint64()))
			wg.Go(func() {
				for range deadOps {
					if d, o := g.claim(cr, deadQueue); o == answered {
						switch roll := cr.IntN(10); {
						case roll < 6:
							g.settle(cr, deadQueue, d, true)
						case roll < 8:
							g.settle(cr, deadQueue, d, false)
						}
					}
					g.made.Add(1)
				}
			})
		}

		for range nextConsumers {
			cr := rand.New(rand.NewPCG(r.Uint64(), r.Uint64()))
			wg.Go(func() {
				for range nextOps {
					if d, o := g.claim(cr, nextQueue); o == answered {
						switch roll := cr.IntN(100); {
						case roll < 70:
							g.settle(cr, nextQueue, d, true)
						case roll < 85:
							g.settle(cr, nextQueue, d, false)
						}
					}
					g.made.Add(1)
				}
			})
		}

		// The clock moves once a round, the lead in one of three, and in one of three
		// a node runs the lifecycle pass, each at a point of the round the seed picks.
		// A clock that moves every round keeps the claims tied at one deadline to a
		// round's: a repair the contract cannot see the end of may have reached any
		// of a tie, and the worlds it must keep double with each. The clock moves
		// among the round's calls in one round of four and before them otherwise:
		// a call beside the move may have landed on either side of it, which leaves
		// every item it touched due at one of two times until a claim says which,
		// and with a backlog those choices multiply. The races between the clock and
		// a call are each run in every order by the orderings test.
		wait := func(at int64) {
			for g.made.Load() < at {
				time.Sleep(time.Millisecond)
			}
		}
		if tickAt := 1 + r.Int64N(roundOps-1); besideCalls {
			wg.Go(func() {
				wait(tickAt)
				g.tick(step)
			})
		}
		moveAt, sweepAt, sweeper := 1+r.Int64N(roundOps-1), 1+r.Int64N(roundOps-1), nodes[r.IntN(size)]
		if r.IntN(3) == 0 {
			wg.Go(func() {
				wait(moveAt)
				group.moveAway()
			})
		}
		if r.IntN(3) == 0 {
			wg.Go(func() {
				wait(sweepAt)
				g.sweep(sweeper)
			})
		}
		wg.Wait()
		g.settleRound(lag, group, nodes, dice)
	}

	// THE QUEUES DRAIN. Raft stops faulting; the clock passes every deadline, backoff
	// and delay, and every queue is claimed and acked until it answers empty on a
	// pass with nothing left.
	lag.setFaults(&script{})
	r := rand.New(rand.NewPCG(seed, 30))
	for pass := 0; ; pass++ {
		if pass == 12 {
			t.Fatalf("the queues never drained: %s", g.seen.String())
		}
		g.tick(2 * time.Minute)
		// A pass is quiet when no claim in it handed out an item or may have. A claim
		// declined or unreached handed out nothing, and is asked again after a pause:
		// a cut the network profile makes heals on its own clock.
		quiet := true
		for _, q := range []queueName{jobsQueue, deadQueue, nextQueue} {
			for tries := 0; ; tries++ {
				if tries == 200 {
					quiet = false
					break
				}
				d, o := g.claim(r, q)
				if o == empty {
					break
				}
				switch o {
				case answered:
					quiet = false
					g.settle(r, q, d, true)
				case unknown:
					quiet = false
					time.Sleep(10 * time.Millisecond)
				default:
					time.Sleep(10 * time.Millisecond)
				}
			}
		}
		g.settleRound(lag, group, nodes, &script{})
		if quiet {
			break
		}
	}

	ops := g.h.Ops()
	m := newQueueContract(gauntletBudgets, g.slack)
	t.Logf("%d calls, term %d, at most %d open at a round's end: %s", len(ops), lag.termNow(), g.mostOpen, g.seen.String())
	t.Logf("answers lost: %s", g.lost.String())
	failed := m.checkSets(ops)
	t.Logf("checked in %d steps, at most %d worlds in one set", m.steps, m.widest)
	for _, f := range failed {
		var b strings.Builder
		explained := make(map[int]bool, len(f.Order))
		for _, i := range f.Order {
			explained[i] = true
		}
		b.WriteString("\n  and after them none of:")
		shown := 0
		for i, op := range ops {
			if m.Key(op.In) == f.Key && !explained[i] && shown < 40 {
				fmt.Fprintf(&b, "\n  %s", describedQueueOp(op))
				shown++
			}
		}
		t.Errorf("%s is not explained by the queue's contract (seed %d): some order explains %d of its calls, made first, and none more:%s",
			f.Key, seed, len(f.Order), b.String())
	}
}
