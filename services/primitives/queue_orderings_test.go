package primitives

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/taubyte/tau/pkg/linearizable"
	"github.com/taubyte/tau/pkg/queue"
	"github.com/taubyte/tau/pkg/raft"
)

// A race between the queue's timers and its callers, run in every order. The timers
// are not goroutines: a visibility timeout, a backoff, a delay, a horizon and a start
// window are each a time the clock passes, and what passing it changes is decided by
// the next call against the clock. So a race's points are the clock passing a time
// and each caller's call, and every interleaving of its actors' points runs in a
// synctest bubble of its own, where the clock is the bubble's and passing a time is
// sleeping until it. Each call takes the group's lock, so a point is atomic and the
// orders of the points are every interleaving there is. The history each order
// leaves is checked against the queue's contract.

// point is one step of a race: the clock passing a time, or one call.
type point interface {
	label() string
	take(r *raced)
}

// raced is one order of one race as it runs: its queues over one store, and what
// its calls answered.
type raced struct {
	group      *queue.Group
	queues     map[queueName]*queue.Queue
	h          linearizable.History[queueIn, queueOut]
	deliveries map[string]queue.Delivery
	starts     int64
}

func newRaced(t *testing.T) *raced {
	group, err := queue.NewGroup(raft.NewMockCluster())
	if err != nil {
		t.Fatal(err)
	}
	r := &raced{group: group, queues: map[queueName]*queue.Queue{}, deliveries: map[string]queue.Delivery{}}
	for q, b := range contractBudgets {
		cfg := queue.Config{
			Name: q.String(), VisibilityTimeout: b.visibility, Delay: b.delay, MaxAttempts: b.attempts,
			RetryInterval: b.interval, RetryFactor: b.factor, RetryCeiling: b.ceiling, MaxBytes: b.size,
		}
		if b.dead != 0 {
			cfg.DeadLetter = b.dead.String()
		}
		opened, err := group.Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		r.queues[q] = opened
	}
	passes{}.take(r)
	return r
}

func outcomeOfQueue(err error) outcome {
	switch {
	case err == nil:
		return answered
	case errors.Is(err, queue.ErrNoItem):
		return empty
	case errors.Is(err, queue.ErrStaleDelivery):
		return stale
	case errors.Is(err, queue.ErrNotFound):
		return notFound
	case errors.Is(err, queue.ErrFull):
		return full
	}
	return unknown
}

// passes is the clock passing d.
type passes struct{ d time.Duration }

func (p passes) label() string { return "the clock passes " + p.d.String() }

func (p passes) take(r *raced) {
	time.Sleep(p.d)
	to := time.Now().UnixNano()
	call := r.h.Call(queueIn{call: ticking, to: to})
	call.Return(queueOut{})
}

// pushes is a push of id, remembered for remember past now once acked.
type pushes struct {
	q        queueName
	id       string
	remember time.Duration
}

func (p pushes) label() string { return "push " + p.id }

func (p pushes) take(r *raced) {
	item := queue.Item{ID: p.id, Data: []byte(p.id)}
	in := queueIn{call: pushing, queue: p.q, id: p.id, data: p.id}
	if p.remember > 0 {
		item.Remember = time.Now().Add(p.remember)
		in.remember = item.Remember.UnixNano()
	}
	call := r.h.Call(in)
	call.Return(queueOut{outcome: outcomeOfQueue(r.queues[p.q].PushWith([]queue.Item{item}))})
}

// starts is a start of id until within past now.
type starts struct {
	id     string
	within time.Duration
}

func (s starts) label() string { return "start " + s.id }

func (s starts) take(r *raced) {
	r.starts++
	until := time.Now().Add(s.within)
	call := r.h.Call(queueIn{call: startingRun, queue: jobsQueue, id: s.id, data: s.id, start: r.starts, horizon: until.UnixNano()})
	call.Return(queueOut{outcome: outcomeOfQueue(r.queues[jobsQueue].Start(s.id, []byte(s.id), until))})
}

// claims is a claim of q, its delivery kept as as.
type claims struct {
	q  queueName
	as string
}

func (c claims) label() string { return "claim " + c.q.String() }

func (c claims) take(r *raced) {
	call := r.h.Call(queueIn{call: claiming, queue: c.q})
	d, err := r.queues[c.q].Claim()
	if err != nil {
		call.Return(queueOut{outcome: outcomeOfQueue(err)})
		return
	}
	r.deliveries[c.as] = d
	call.Return(queueOut{outcome: answered, got: delivered{
		id: d.ID, run: d.Run, data: string(d.Data), attempt: d.Attempt,
		deadline: d.Deadline.UnixNano(), horizon: d.Horizon.UnixNano(), token: d.Token,
	}})
}

// settles is an ack, or a nack, of the delivery kept as of.
type settles struct {
	q    queueName
	of   string
	done bool
}

func (s settles) label() string {
	if s.done {
		return "ack " + s.of
	}
	return "nack " + s.of
}

func (s settles) take(r *raced) {
	d := r.deliveries[s.of]
	in := queueIn{call: acking, queue: s.q, id: d.ID, run: d.Run, token: d.Token}
	settle := r.queues[s.q].Ack
	if !s.done {
		in.call, settle = nacking, r.queues[s.q].Nack
	}
	call := r.h.Call(in)
	call.Return(queueOut{outcome: outcomeOfQueue(settle(d))})
}

// sweeps is a sweep of q.
type sweeps struct{ q queueName }

func (s sweeps) label() string { return "sweep " + s.q.String() }

func (s sweeps) take(r *raced) {
	call := r.h.Call(queueIn{call: sweeping, queue: s.q})
	r.queues[s.q].Sweep()
	call.Return(queueOut{outcome: answered})
}

// interleavings is every order of the actors' points that keeps each actor's own.
func interleavings(actors [][]point) [][]point {
	left := 0
	for _, a := range actors {
		left += len(a)
	}
	if left == 0 {
		return [][]point{nil}
	}
	var out [][]point
	for i, a := range actors {
		if len(a) == 0 {
			continue
		}
		rest := make([][]point, len(actors))
		copy(rest, actors)
		rest[i] = a[1:]
		for _, tail := range interleavings(rest) {
			out = append(out, append([]point{a[0]}, tail...))
		}
	}
	return out
}

// race is the points before the race, its actors, and the points after it that
// show what it left.
type race struct {
	name          string
	before, after []point
	actors        [][]point
}

// run takes order in a bubble, each actor's points on its own goroutine, released
// one at a time.
func (rc race) run(t *testing.T, order []point) []linearizable.Op[queueIn, queueOut] {
	var ops []linearizable.Op[queueIn, queueOut]
	synctest.Test(t, func(t *testing.T) {
		r := newRaced(t)
		for _, p := range rc.before {
			p.take(r)
		}
		type turn struct {
			p    point
			done chan struct{}
		}
		turns := make([]chan turn, len(rc.actors))
		at := map[point]int{}
		for i, a := range rc.actors {
			turns[i] = make(chan turn)
			for _, p := range a {
				at[p] = i
			}
			go func() {
				for next := range turns[i] {
					next.p.take(r)
					close(next.done)
				}
			}()
		}
		for _, p := range order {
			done := make(chan struct{})
			turns[at[p]] <- turn{p: p, done: done}
			<-done
		}
		for _, c := range turns {
			close(c)
		}
		for _, p := range rc.after {
			p.take(r)
		}
		ops = r.h.Ops()
	})
	return ops
}

// EVERY RACE BETWEEN THE QUEUE'S TIMERS AND ITS CALLERS KEEPS THE CONTRACT IN EVERY
// ORDER: a late ack or nack against the visibility timeout and a rival's claim, a
// claim against a backoff and a delay, a push against the horizon that remembers an
// acked item and the sweep that forgets it, a start against its window, and the ack
// of a last attempt against the expiry that buries it.
func TestEveryRaceBetweenTheQueuesTimersAndItsCallersKeepsTheContract(t *testing.T) {
	ack := settles{q: jobsQueue, of: "first", done: true}
	nack := settles{q: jobsQueue, of: "first"}
	for _, rc := range []race{
		{
			name:   "an ack, the visibility timeout and a rival's claim",
			before: []point{pushes{q: jobsQueue, id: "a"}, claims{q: jobsQueue, as: "first"}},
			actors: [][]point{{passes{d: time.Minute}}, {ack}, {claims{q: jobsQueue, as: "rival"}}},
			after:  []point{passes{d: time.Minute}, claims{q: jobsQueue, as: "after"}},
		},
		{
			name:   "a nack, the visibility timeout and a rival's claim",
			before: []point{pushes{q: jobsQueue, id: "a"}, claims{q: jobsQueue, as: "first"}},
			actors: [][]point{{passes{d: time.Minute}}, {nack}, {claims{q: jobsQueue, as: "rival"}}},
			after:  []point{passes{d: time.Minute}, claims{q: jobsQueue, as: "after"}},
		},
		{
			name:   "a claim and a backoff",
			before: []point{pushes{q: jobsQueue, id: "a"}, claims{q: jobsQueue, as: "first"}, nack},
			actors: [][]point{{passes{d: 5 * time.Second}, passes{d: 5 * time.Second}}, {claims{q: jobsQueue, as: "early"}, claims{q: jobsQueue, as: "late"}}},
		},
		{
			name:   "a claim and a delay",
			before: []point{pushes{q: nextQueue, id: "n"}},
			actors: [][]point{{passes{d: 10 * time.Second}, passes{d: 5 * time.Second}}, {claims{q: nextQueue, as: "early"}, claims{q: nextQueue, as: "late"}}},
		},
		{
			name:   "a push, the horizon and the sweep that forgets",
			before: []point{pushes{q: jobsQueue, id: "a", remember: time.Minute}, claims{q: jobsQueue, as: "first"}, ack},
			actors: [][]point{{passes{d: time.Minute}}, {pushes{q: jobsQueue, id: "a", remember: time.Minute}}, {sweeps{q: jobsQueue}}},
			after:  []point{claims{q: jobsQueue, as: "after"}},
		},
		{
			name:   "a start, its window and the sweep that forgets",
			before: []point{starts{id: "s", within: time.Minute}, claims{q: jobsQueue, as: "first"}, ack},
			actors: [][]point{{passes{d: time.Minute}}, {starts{id: "s", within: time.Minute}}, {sweeps{q: jobsQueue}}},
			after:  []point{claims{q: jobsQueue, as: "after"}},
		},
		{
			name: "the ack of a last attempt and the expiry that buries it",
			before: []point{
				pushes{q: jobsQueue, id: "a"}, claims{q: jobsQueue, as: "first"}, nack,
				passes{d: 10 * time.Second}, claims{q: jobsQueue, as: "last"},
			},
			actors: [][]point{{passes{d: time.Minute}}, {settles{q: jobsQueue, of: "last", done: true}}, {sweeps{q: jobsQueue}}},
			after:  []point{claims{q: deadQueue, as: "buried"}, claims{q: jobsQueue, as: "after"}},
		},
	} {
		t.Run(rc.name, func(t *testing.T) {
			orders := interleavings(rc.actors)
			for _, order := range orders {
				ops := rc.run(t, order)
				m := newQueueContract(contractBudgets, 0)
				if linearizable.Check[*worlds, queueIn, queueOut](m, ops).Linearizable {
					continue
				}
				labels := make([]string, len(order))
				for i, p := range order {
					labels[i] = p.label()
				}
				var b strings.Builder
				for _, op := range ops {
					fmt.Fprintf(&b, "\n  %s", describedQueueOp(op))
				}
				t.Errorf("in the order %s the contract explains nothing:%s", strings.Join(labels, ", "), b.String())
			}
			t.Logf("%d orders", len(orders))
		})
	}
}
