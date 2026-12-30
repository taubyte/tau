package primitives

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/pkg/linearizable"
)

// The queue's contract, as pkg/queue/doc.go, its methods' docs, the WIT's queue and
// this service's send state it, as a sequential object: one transition per entry,
// one writer, one lock over every queue of the group.
//
//	push   -> ready(now+delay), or nothing while the queue holds the id and run:
//	          waiting, claimed, or acked and remembered until its Remember
//	start  -> nothing while a start of the id is inside its window; else a run under
//	          a number no start on the group gave before, ready(now+delay), and a
//	          window until the starter's horizon (or now) and the send slack
//	claim  -> first every expired claim: ready(deadline+backoff), or buried once its
//	          attempts are spent; then the item deliverable longest, claimed until
//	          now+visibility, its attempt one more; nothing when none is deliverable
//	ack    -> a claimed item whose token it carries: gone, or done until Remember
//	          while that is ahead; an item the queue does not hold is not found, and
//	          one it holds otherwise is stale
//	nack   -> as ack's check, then ready(now+backoff) or buried
//	sweep  -> the claim's first pass, without a claim
//	bury   -> into the dead letter, deliverable now with attempts reset, unless it
//	          holds the id and run already
//	push past a declared size is refused and adds nothing
//
// A delivery carries its id, run, data as pushed, attempt, a deadline of
// now+visibility, a token, and a horizon no earlier than the latest it can still be
// out if every attempt left fails.
//
// THE STATE IS A SET OF WORLDS. A claim whose answer was lost took one of the items
// due first, or none; a start's number is told only by a delivery; a failed claim or
// sweep may have moved some of the expired claims before it stopped. No caller sees
// those choices, and pkg/linearizable's Step answers one state, so a state here is
// every world the calls so far can have left, and a call is explained when some
// world explains it.

// queueName is one of the queues the gauntlet declares.
type queueName uint8

const (
	jobsQueue queueName = iota + 1
	deadQueue
	nextQueue
)

func (q queueName) String() string {
	switch q {
	case jobsQueue:
		return "jobs"
	case deadQueue:
		return "jobs-dead"
	case nextQueue:
		return "next"
	}
	return "queue" + strconv.Itoa(int(q))
}

// queueCall is what a queueIn is.
type queueCall uint8

const (
	pushing queueCall = iota
	startingRun
	claiming
	acking
	nacking
	sweeping
	ticking
)

// queueIn is one call on the group: on a queue, or the clock moving.
type queueIn struct {
	call  queueCall
	queue queueName
	id    string
	run   uint64
	data  string
	// remember is a push's Remember, in unix nanos: its horizon and the send slack.
	remember int64
	// horizon is a start's, in unix nanos.
	horizon int64
	// start names the run a start begins until a delivery tells its number.
	start int64
	token string
	// to is the clock's time once it has moved.
	to int64
}

// outcome is how a call ended.
type outcome uint8

const (
	answered outcome = iota
	// unknown may have taken effect, wholly or, for a claim or a sweep, as far as it
	// got.
	unknown
	// declined did nothing it was asked: a node that may not write. A claim may
	// have moved expired claims before it was declined.
	declined
	empty
	stale
	notFound
	full
	// unreached never reached a node, so nothing ran, a claim's repair included.
	unreached
)

func (o outcome) String() string {
	return [...]string{"answered", "unknown", "declined", "empty", "stale", "not found", "full", "unreached"}[o]
}

// queueOut is what a call answered.
type queueOut struct {
	outcome outcome
	got     delivered
}

// delivered is a claim's answer.
type delivered struct {
	id       string
	run      uint64
	data     string
	attempt  uint32
	deadline int64
	horizon  int64
	token    string
}

// budget is a queue as declared.
type budget struct {
	visibility time.Duration
	delay      time.Duration
	interval   time.Duration
	factor     float64
	ceiling    time.Duration
	attempts   uint32
	size       int64
	// dead is the declared dead letter, zero for one nobody claims.
	dead queueName
}

// backoff is the retry delay after attempt n failed: interval * factor^(n-1), held
// at the ceiling; no interval is none.
func (b budget) backoff(n uint32) int64 {
	if b.interval == 0 {
		return 0
	}
	factor := b.factor
	if factor == 0 {
		factor = 1
	}
	d := float64(b.interval) * math.Pow(factor, float64(max(n, 1)-1))
	if b.ceiling > 0 && d > float64(b.ceiling) {
		return int64(b.ceiling)
	}
	return int64(d)
}

// latest is the latest an item claimed for attempt n until deadline can still be
// out, if every attempt it has left fails.
func (b budget) latest(n uint32, deadline int64) int64 {
	at := deadline
	for k := n; k < b.attempts; k++ {
		at += b.backoff(k) + int64(b.visibility)
	}
	return at
}

// phase is where a world holds an item.
type phase uint8

const (
	waiting phase = iota
	claimed
	done
)

// slot is one item one queue holds in one world. A run below zero is a start's, not
// yet numbered: the start call that began it, negated.
type slot struct {
	queue    queueName
	id       string
	run      int64
	data     string
	phase    phase
	at       int64
	attempts uint32
	token    string
	remember int64
}

// window is the start of an id inside its window.
type window struct {
	id    string
	until int64
}

// world is one state the group can be in.
type world struct {
	now     int64
	slots   []slot
	windows []window
	// numbers is every number a start has been told to have, ascending.
	numbers []uint64
}

// worldID is a world's identity: two worlds alike in every field share one.
type worldID [16]byte

// id is w's identity, its fields encoded into buf, which it reuses.
func (w world) id(buf *[]byte) worldID {
	b := binary.AppendVarint((*buf)[:0], w.now)
	str := func(b []byte, s string) []byte { return append(binary.AppendUvarint(b, uint64(len(s))), s...) }
	b = binary.AppendUvarint(b, uint64(len(w.slots)))
	for _, s := range w.slots {
		b = binary.AppendUvarint(b, uint64(s.queue))
		b = str(b, s.id)
		b = binary.AppendVarint(b, s.run)
		b = str(b, s.data)
		b = binary.AppendUvarint(b, uint64(s.phase))
		b = binary.AppendVarint(b, s.at)
		b = binary.AppendUvarint(b, uint64(s.attempts))
		b = str(b, s.token)
		b = binary.AppendVarint(b, s.remember)
	}
	b = binary.AppendUvarint(b, uint64(len(w.windows)))
	for _, x := range w.windows {
		b = str(b, x.id)
		b = binary.AppendVarint(b, x.until)
	}
	b = binary.AppendUvarint(b, uint64(len(w.numbers)))
	for _, n := range w.numbers {
		b = binary.AppendUvarint(b, n)
	}
	*buf = b
	sum := sha256.Sum256(b)
	return worldID(sum[:16])
}

func (w world) clone() world {
	return world{now: w.now, slots: slices.Clone(w.slots), windows: slices.Clone(w.windows), numbers: slices.Clone(w.numbers)}
}

func compareSlots(a, b slot) int {
	return cmp.Or(cmp.Compare(a.queue, b.queue), strings.Compare(a.id, b.id), cmp.Compare(a.run, b.run))
}

// find is the slot of q holding id under run, by its index.
func (w world) find(q queueName, id string, run int64) (int, bool) {
	return slices.BinarySearchFunc(w.slots, slot{queue: q, id: id, run: run}, compareSlots)
}

func (w *world) put(s slot) {
	i, found := w.find(s.queue, s.id, s.run)
	if found {
		w.slots[i] = s
		return
	}
	w.slots = slices.Insert(w.slots, i, s)
}

func (w *world) drop(i int) { w.slots = slices.Delete(w.slots, i, i+1) }

// holds is whether q holds id under run now: waiting, claimed, or done and still
// remembered.
func (w world) holds(q queueName, id string, run int64) bool {
	i, found := w.find(q, id, run)
	if !found {
		return false
	}
	s := w.slots[i]
	return s.phase != done || s.at > w.now
}

// forgetting is w without what its clock has passed: an acked item no longer
// remembered and a start's window that has closed. No call tells either from one
// never there, and the clock never goes back, so two worlds apart only in them are
// one world.
func (w world) forgetting() world {
	w.slots = slices.DeleteFunc(w.slots, func(s slot) bool { return s.phase == done && s.at <= w.now })
	w.windows = slices.DeleteFunc(w.windows, func(x window) bool { return x.until <= w.now })
	return w
}

// held is the bytes q's waiting and claimed items hold.
func (w world) held(q queueName) int64 {
	var n int64
	for _, s := range w.slots {
		if s.queue == q && s.phase != done {
			n += int64(len(s.data))
		}
	}
	return n
}

// queueContract is the queue's contract over the gauntlet's queues, a state being
// a set of worlds.
type queueContract struct {
	budgets map[queueName]budget
	// slack is what this service adds to a horizon: how long a client asks again.
	slack int64

	// widest is the most worlds one set held, and steps how many steps were taken.
	widest, steps int
	buf           []byte
}

// worlds is a set of worlds, each under its id. A state is never changed once made,
// so a set the search has let go of is collected.
type worlds map[worldID]world

func newQueueContract(budgets map[queueName]budget, slack time.Duration) *queueContract {
	return &queueContract{budgets: budgets, slack: int64(slack)}
}

func (m *queueContract) Init() *worlds {
	w := world{}
	return &worlds{w.id(&m.buf): w}
}

// Join is the state holding the worlds of every one of states.
func (m *queueContract) Join(states ...*worlds) *worlds {
	all := make(worlds, len(*states[0]))
	for _, s := range states {
		maps.Copy(all, *s)
	}
	m.widest = max(m.widest, len(all))
	return &all
}

// checkSets checks each key's calls with linearizable.CheckJoining, answering each
// key no set of orders explains with the largest set of its calls one does, as
// indices into ops.
func (m *queueContract) checkSets(ops []queueOp) []linearizable.Failed[string] {
	var keys []string
	byKey := map[string][]int{}
	for i, op := range ops {
		k := m.Key(op.In)
		if _, ok := byKey[k]; !ok {
			keys = append(keys, k)
		}
		byKey[k] = append(byKey[k], i)
	}
	var failed []linearizable.Failed[string]
	for _, k := range keys {
		at := byKey[k]
		calls := make([]queueOp, len(at))
		for i, j := range at {
			calls[i] = ops[j]
		}
		r := linearizable.CheckJoining[*worlds, queueIn, queueOut](m, calls)
		if r.Linearizable {
			continue
		}
		for i, j := range r.Order {
			r.Order[i] = at[j]
		}
		failed = append(failed, linearizable.Failed[string]{Key: k, Result: r})
	}
	return failed
}

// Key is the part of the group a call touches: jobs and its dead letter, which a
// burial joins and which alone take starts, or next.
func (m *queueContract) Key(in queueIn) string {
	if in.queue == nextQueue {
		return nextQueue.String()
	}
	return jobsQueue.String()
}

func (m *queueContract) Step(s *worlds, in queueIn, out queueOut) (*worlds, bool) {
	m.steps++
	next := worlds{}
	for _, w := range *s {
		for _, after := range m.step(w, in, out) {
			next[after.id(&m.buf)] = after
		}
	}
	if len(next) == 0 {
		return s, false
	}
	m.widest = max(m.widest, len(next))
	return &next, true
}

// step is every world w can become by in answering out.
func (m *queueContract) step(w world, in queueIn, out queueOut) []world {
	switch in.call {
	case ticking:
		if in.to < w.now {
			return nil
		}
		w = w.clone()
		w.now = in.to
		return []world{w.forgetting()}
	case pushing:
		return m.settled(w, out.outcome, func(w world) (world, outcome) {
			return m.push(w, in.queue, in.id, int64(in.run), in.data, in.remember)
		})
	case startingRun:
		return m.settled(w, out.outcome, func(w world) (world, outcome) { return m.start(w, in) })
	case acking, nacking:
		return m.settled(w, out.outcome, func(w world) (world, outcome) { return m.settle(w, in) })
	case claiming:
		return m.claim(w, in.queue, out)
	case sweeping:
		if out.outcome == answered {
			return []world{m.repaired(w, in.queue)}
		}
		return m.repairs(w, in.queue)
	}
	return nil
}

// settled is what a call of one entry leaves: its own answer, which apply must
// agree with; nothing, declined or unreached; either, unknown.
func (m *queueContract) settled(w world, o outcome, apply func(world) (world, outcome)) []world {
	switch o {
	case declined, unreached:
		return []world{w}
	case unknown:
		after, said := apply(w.clone())
		if said == answered {
			return []world{w, after}
		}
		return []world{w}
	}
	after, said := apply(w.clone())
	if said != o {
		return nil
	}
	return []world{after}
}

// push adds an item q does not hold, or nothing.
func (m *queueContract) push(w world, q queueName, id string, run int64, data string, remember int64) (world, outcome) {
	if w.holds(q, id, run) {
		return w, answered
	}
	b := m.budgets[q]
	if b.size > 0 && w.held(q)+int64(len(data)) > b.size {
		return w, full
	}
	w.put(slot{queue: q, id: id, run: run, data: data, phase: waiting, at: w.now + int64(b.delay), remember: remember})
	return w, answered
}

// start begins a run of id unless a start of it is inside its window.
func (m *queueContract) start(w world, in queueIn) (world, outcome) {
	at, found := slices.BinarySearchFunc(w.windows, in.id, func(x window, id string) int { return strings.Compare(x.id, id) })
	if found && w.windows[at].until > w.now {
		return w, answered
	}
	w, said := m.push(w, in.queue, in.id, -in.start, in.data, 0)
	if said != answered {
		return w, said
	}
	if found {
		w.windows = slices.Delete(w.windows, at, at+1)
	}
	if until := max(in.horizon, w.now) + m.slack; until > w.now {
		w.windows = slices.Insert(w.windows, at, window{id: in.id, until: until})
	}
	return w, answered
}

// settle is an ack or a nack of the delivery in carries.
func (m *queueContract) settle(w world, in queueIn) (world, outcome) {
	i, found := w.find(in.queue, in.id, int64(in.run))
	if !found || w.slots[i].phase == done {
		return w, notFound
	}
	s := w.slots[i]
	if s.phase != claimed || s.token != in.token {
		return w, stale
	}
	if in.call == nacking {
		return m.fail(w, i, w.now), answered
	}
	if s.remember > w.now {
		s.phase, s.at = done, s.remember
		w.slots[i] = s
		return w, answered
	}
	w.drop(i)
	return w, answered
}

// fail takes slot i off the claimed side, failed at failedAt.
func (m *queueContract) fail(w world, i int, failedAt int64) world {
	s := w.slots[i]
	b := m.budgets[s.queue]
	if s.attempts >= b.attempts {
		w.drop(i)
		if b.dead != 0 && !w.holds(b.dead, s.id, s.run) {
			w.put(slot{queue: b.dead, id: s.id, run: s.run, data: s.data, phase: waiting, at: w.now})
		}
		return w
	}
	s.phase, s.at = waiting, failedAt+b.backoff(s.attempts)
	w.slots[i] = s
	return w
}

// expired is q's claims whose deadline has come, by deadline, grouped where two
// share one.
func (w world) expired(q queueName) [][]slot {
	var due []slot
	for _, s := range w.slots {
		if s.queue == q && s.phase == claimed && s.at <= w.now {
			due = append(due, s)
		}
	}
	slices.SortStableFunc(due, func(a, b slot) int { return cmp.Compare(a.at, b.at) })
	var groups [][]slot
	for _, s := range due {
		if n := len(groups); n > 0 && groups[n-1][0].at == s.at {
			groups[n-1] = append(groups[n-1], s)
			continue
		}
		groups = append(groups, []slot{s})
	}
	return groups
}

// failing moves these expired claims, each at its deadline.
func (m *queueContract) failing(w world, these []slot) world {
	w = w.clone()
	for _, s := range these {
		i, _ := w.find(s.queue, s.id, s.run)
		w = m.fail(w, i, s.at)
	}
	return w
}

// repaired is w once every expired claim of q has moved.
func (m *queueContract) repaired(w world, q queueName) world {
	return m.failing(w, slices.Concat(w.expired(q)...))
}

// repairs is every world a pass over q's expired claims can leave, stopped at any
// point: each earlier deadline moved before a later one, two of one deadline in an
// order the docs do not give.
func (m *queueContract) repairs(w world, q queueName) []world {
	out := []world{w}
	var before []slot
	for _, group := range w.expired(q) {
		for mask := 1; mask < 1<<len(group); mask++ {
			these := slices.Clone(before)
			for j, s := range group {
				if mask&(1<<j) != 0 {
					these = append(these, s)
				}
			}
			out = append(out, m.failing(w, these))
		}
		before = append(before, group...)
	}
	return out
}

// claim is a claim of q answering out.
func (m *queueContract) claim(w world, q queueName, out queueOut) []world {
	switch out.outcome {
	case unreached:
		return []world{w}
	case declined:
		return m.repairs(w, q)
	case unknown:
		ws := m.repairs(w, q)
		whole := m.repaired(w, q)
		for _, i := range whole.due(q) {
			ws = append(ws, m.take(whole, i, whole.slots[i].run))
		}
		return ws
	case empty:
		whole := m.repaired(w, q)
		if len(whole.due(q)) > 0 {
			return nil
		}
		return []world{whole}
	case answered:
		whole := m.repaired(w, q)
		got := out.got
		b := m.budgets[q]
		if got.deadline != whole.now+int64(b.visibility) || got.horizon < b.latest(got.attempt, got.deadline) || got.token == "" {
			return nil
		}
		var ws []world
		for _, i := range whole.due(q) {
			s := whole.slots[i]
			if s.id != got.id || s.data != got.data || s.attempts+1 != got.attempt || s.token == got.token {
				continue
			}
			switch {
			case s.run == int64(got.run):
			case s.run < 0 && got.run > 0 && !slices.Contains(whole.numbers, got.run):
			default:
				continue
			}
			after := m.take(whole, i, int64(got.run))
			j, _ := after.find(q, got.id, int64(got.run))
			after.slots[j].token = got.token
			ws = append(ws, after)
		}
		return ws
	}
	return nil
}

// due is the slots of q deliverable longest: waiting, due by now, none due earlier.
func (w world) due(q queueName) []int {
	var first []int
	soonest := int64(math.MaxInt64)
	for i, s := range w.slots {
		if s.queue != q || s.phase != waiting || s.at > w.now {
			continue
		}
		switch {
		case s.at < soonest:
			soonest, first = s.at, []int{i}
		case s.at == soonest:
			first = append(first, i)
		}
	}
	return first
}

// take claims slot i under run, numbering a start's run where it had none; its token
// is a claim's, unknown until the claim's answer says it.
func (m *queueContract) take(w world, i int, run int64) world {
	w = w.clone()
	s := w.slots[i]
	if s.run != run {
		w = w.numbered(s.run, uint64(run))
		i, _ = w.find(s.queue, s.id, run)
		s = w.slots[i]
	}
	s.phase, s.at, s.attempts, s.token = claimed, w.now+int64(m.budgets[s.queue].visibility), s.attempts+1, ""
	w.slots[i] = s
	return w
}

// numbered is w once the start that began the run below zero is told its number.
func (w world) numbered(start int64, n uint64) world {
	for i := range w.slots {
		if w.slots[i].run == start {
			w.slots[i].run = int64(n)
		}
	}
	slices.SortFunc(w.slots, compareSlots)
	at, _ := slices.BinarySearch(w.numbers, n)
	w.numbers = slices.Insert(w.numbers, at, n)
	return w
}

// describedQueueOp is one call, for a failure's history.
func describedQueueOp(op linearizable.Op[queueIn, queueOut]) string {
	ret := strconv.FormatInt(op.Return, 10)
	if op.Return == linearizable.Never {
		ret = "never"
	}
	in, out := op.In, op.Out
	at := fmt.Sprintf("[%d,%s]", op.Call, ret)
	switch in.call {
	case ticking:
		return fmt.Sprintf("%s the clock moves to %s", at, time.Unix(0, in.to).UTC().Format(time.TimeOnly))
	case sweeping:
		return fmt.Sprintf("%s sweep %s", at, in.queue)
	case pushing:
		return fmt.Sprintf("%s push %s %s/%d %q remember %d: %s", at, in.queue, in.id, in.run, in.data, in.remember, out.outcome)
	case startingRun:
		return fmt.Sprintf("%s start %s %s as #%d horizon %d: %s", at, in.queue, in.id, in.start, in.horizon, out.outcome)
	case acking, nacking:
		verb := "ack"
		if in.call == nacking {
			verb = "nack"
		}
		return fmt.Sprintf("%s %s %s %s/%d token %s: %s", at, verb, in.queue, in.id, in.run, in.token, out.outcome)
	case claiming:
		if out.outcome != answered {
			return fmt.Sprintf("%s claim %s: %s", at, in.queue, out.outcome)
		}
		g := out.got
		return fmt.Sprintf("%s claim %s: %s/%d %q attempt %d deadline %d horizon %d token %s", at, in.queue, g.id, g.run, g.data, g.attempt, g.deadline, g.horizon, g.token)
	}
	return at + " ?"
}

// The budgets the contract's own test reads: one queue burying into another, which
// buries into nothing.
var contractBudgets = map[queueName]budget{
	jobsQueue: {visibility: time.Minute, interval: 10 * time.Second, factor: 2, ceiling: 30 * time.Second, attempts: 2, dead: deadQueue},
	deadQueue: {visibility: time.Minute, attempts: 1},
	nextQueue: {visibility: time.Minute, delay: 15 * time.Second, attempts: 3, size: 4},
}

type queueOp = linearizable.Op[queueIn, queueOut]

// queueOps is calls one after another.
func queueOps(ops ...queueOp) []queueOp {
	for i := range ops {
		ops[i].Call, ops[i].Return = int64(2*i+1), int64(2*i+2)
	}
	return ops
}

func tick(to time.Duration) queueOp {
	return queueOp{In: queueIn{call: ticking, to: int64(to)}}
}

func pushed(q queueName, id string, o outcome) queueOp {
	return queueOp{In: queueIn{call: pushing, queue: q, id: id, data: id}, Out: queueOut{outcome: o}}
}

func pushedRemembering(q queueName, id string, run uint64, until time.Duration) queueOp {
	return queueOp{In: queueIn{call: pushing, queue: q, id: id, run: run, data: id, remember: int64(until)}}
}

func answering(op queueOp, o outcome) queueOp {
	op.Out.outcome = o
	return op
}

func startedRun(id string, call int64, horizon time.Duration, o outcome) queueOp {
	return queueOp{In: queueIn{call: startingRun, queue: jobsQueue, id: id, data: id, start: call, horizon: int64(horizon)}, Out: queueOut{outcome: o}}
}

// claimedAt is a claim answering id's attempt, made at now.
func claimedAt(q queueName, id string, run uint64, attempt uint32, now time.Duration, token string) queueOp {
	b := contractBudgets[q]
	deadline := int64(now + b.visibility)
	return queueOp{In: queueIn{call: claiming, queue: q}, Out: queueOut{outcome: answered, got: delivered{
		id: id, run: run, data: id, attempt: attempt, deadline: deadline, horizon: b.latest(attempt, deadline), token: token,
	}}}
}

func claimedNothing(q queueName, o outcome) queueOp {
	return queueOp{In: queueIn{call: claiming, queue: q}, Out: queueOut{outcome: o}}
}

func settledAs(call queueCall, q queueName, id string, run uint64, token string, o outcome) queueOp {
	return queueOp{In: queueIn{call: call, queue: q, id: id, run: run, token: token}, Out: queueOut{outcome: o}}
}

// contractCase is a history and whether the queue's contract explains it.
type contractCase struct {
	name string
	ok   bool
	ops  []queueOp
}

// THE QUEUE CONTRACT REFUSES WHAT A QUEUE NEVER DOES, and explains what it does. A
// contract that explained every history would pass a queue handing one item to two
// consumers, so each rule is shown refusing a history that breaks it.
func TestTheQueueContractRefusesWhatAQueueNeverDoes(t *testing.T) {
	check := func(ops []queueOp) bool {
		m := newQueueContract(contractBudgets, 30*time.Second)
		whole := linearizable.Check[*worlds, queueIn, queueOut](m, ops).Linearizable
		if sets := linearizable.CheckJoining[*worlds, queueIn, queueOut](m, ops).Linearizable; sets != whole {
			t.Errorf("checked by orders, the history is linearizable: %v; by sets of calls: %v", whole, sets)
		}
		return whole
	}
	for _, c := range []contractCase{
		{"an item is claimed, acked, and gone", true, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"),
			settledAs(acking, jobsQueue, "a", 0, "t1", answered), claimedNothing(jobsQueue, empty))},
		{"a claimed item is handed out again before its deadline", false, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"),
			claimedAt(jobsQueue, "a", 0, 2, 0, "t2"))},
		{"an expired claim comes back after its backoff", true, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"),
			tick(time.Minute+5*time.Second), claimedNothing(jobsQueue, empty),
			tick(time.Minute+10*time.Second), claimedAt(jobsQueue, "a", 0, 2, time.Minute+10*time.Second, "t2"))},
		{"an expired claim comes back before its backoff", false, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"),
			tick(time.Minute+5*time.Second), claimedAt(jobsQueue, "a", 0, 2, time.Minute+5*time.Second, "t2"))},
		{"a late ack before anything moved the claim succeeds", true, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"),
			tick(2*time.Minute), settledAs(acking, jobsQueue, "a", 0, "t1", answered))},
		{"a late ack after a claim moved the claim is stale", true, queueOps(
			pushed(jobsQueue, "a", answered), pushed(jobsQueue, "b", answered),
			claimedAt(jobsQueue, "a", 0, 1, 0, "t1"), tick(time.Minute),
			claimedAt(jobsQueue, "b", 0, 1, time.Minute, "t2"),
			settledAs(acking, jobsQueue, "a", 0, "t1", stale))},
		{"a late ack after a claim moved the claim succeeds", false, queueOps(
			pushed(jobsQueue, "a", answered), pushed(jobsQueue, "b", answered),
			claimedAt(jobsQueue, "a", 0, 1, 0, "t1"), tick(time.Minute),
			claimedAt(jobsQueue, "b", 0, 1, time.Minute, "t2"),
			settledAs(acking, jobsQueue, "a", 0, "t1", answered))},
		{"an ack with another delivery's token succeeds", false, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"),
			settledAs(acking, jobsQueue, "a", 0, "t0", answered))},
		{"an exhausted item lands in the dead letter, attempts reset", true, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"),
			settledAs(nacking, jobsQueue, "a", 0, "t1", answered), tick(10*time.Second),
			claimedAt(jobsQueue, "a", 0, 2, 10*time.Second, "t2"),
			settledAs(nacking, jobsQueue, "a", 0, "t2", answered),
			claimedNothing(jobsQueue, empty), claimedAt(deadQueue, "a", 0, 1, 10*time.Second, "t3"),
			settledAs(acking, jobsQueue, "a", 0, "t2", notFound))},
		{"an exhausted item is delivered again where it was", false, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"),
			settledAs(nacking, jobsQueue, "a", 0, "t1", answered), tick(10*time.Second),
			claimedAt(jobsQueue, "a", 0, 2, 10*time.Second, "t2"),
			settledAs(nacking, jobsQueue, "a", 0, "t2", answered), tick(time.Hour),
			claimedAt(jobsQueue, "a", 0, 3, time.Hour, "t3"))},
		{"a push of a held item is one item", false, queueOps(
			pushed(jobsQueue, "a", answered), pushed(jobsQueue, "a", answered),
			claimedAt(jobsQueue, "a", 0, 1, 0, "t1"), claimedAt(jobsQueue, "a", 0, 1, 0, "t2"))},
		{"nothing to claim while an item is due", false, queueOps(
			pushed(jobsQueue, "a", answered), claimedNothing(jobsQueue, empty))},
		{"the item deliverable longest goes first", false, queueOps(
			pushed(jobsQueue, "a", answered), tick(time.Second), pushed(jobsQueue, "b", answered),
			claimedAt(jobsQueue, "b", 0, 1, time.Second, "t1"))},
		{"a lost push may have landed", true, queueOps(
			pushed(jobsQueue, "a", unknown), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"))},
		{"a declined push did not land", false, queueOps(
			pushed(jobsQueue, "a", declined), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"))},
		{"a declined claim may have moved an expired claim", true, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"), tick(2*time.Minute),
			claimedNothing(jobsQueue, declined), settledAs(acking, jobsQueue, "a", 0, "t1", stale))},
		{"an unreached claim moved nothing", false, queueOps(
			pushed(jobsQueue, "a", answered), claimedAt(jobsQueue, "a", 0, 1, 0, "t1"), tick(2*time.Minute),
			claimedNothing(jobsQueue, unreached), settledAs(acking, jobsQueue, "a", 0, "t1", stale))},
		{"a lost claim took the item", true, queueOps(
			pushed(jobsQueue, "a", answered), claimedNothing(jobsQueue, unknown), claimedNothing(jobsQueue, empty))},
		{"an acked item remembered is not pushed again", false, queueOps(
			pushedRemembering(nextQueue, "a", 7, time.Hour), tick(15*time.Second),
			claimedAt(nextQueue, "a", 7, 1, 15*time.Second, "t1"),
			settledAs(acking, nextQueue, "a", 7, "t1", answered),
			pushedRemembering(nextQueue, "a", 7, time.Hour), tick(30*time.Second),
			claimedAt(nextQueue, "a", 7, 1, 30*time.Second, "t2"))},
		{"an acked item is new again once forgotten", true, queueOps(
			pushedRemembering(nextQueue, "a", 7, time.Minute), tick(15*time.Second),
			claimedAt(nextQueue, "a", 7, 1, 15*time.Second, "t1"),
			settledAs(acking, nextQueue, "a", 7, "t1", answered), tick(time.Minute),
			pushedRemembering(nextQueue, "a", 7, time.Hour), tick(time.Minute+15*time.Second),
			claimedAt(nextQueue, "a", 7, 1, time.Minute+15*time.Second, "t2"))},
		{"another run of an id is another item", true, queueOps(
			pushedRemembering(nextQueue, "a", 7, time.Hour), pushedRemembering(nextQueue, "a", 8, time.Hour),
			tick(15*time.Second), claimedAt(nextQueue, "a", 7, 1, 15*time.Second, "t1"),
			claimedAt(nextQueue, "a", 8, 1, 15*time.Second, "t2"))},
		{"a push past the size is refused", true, queueOps(
			pushedRemembering(nextQueue, "abcd", 1, 0), answering(pushedRemembering(nextQueue, "e", 1, 0), full))},
		{"a push past the size adds nothing", false, queueOps(
			pushedRemembering(nextQueue, "abcd", 1, 0), answering(pushedRemembering(nextQueue, "e", 1, 0), full),
			tick(15*time.Second), claimedAt(nextQueue, "abcd", 1, 1, 15*time.Second, "t1"),
			claimedAt(nextQueue, "e", 1, 1, 15*time.Second, "t2"))},
		{"a push within the size is refused", false, queueOps(
			answering(pushedRemembering(nextQueue, "abcd", 1, 0), full))},
		{"a start asked again in its window is its run", false, queueOps(
			startedRun("s", 1, time.Minute, answered), startedRun("s", 2, time.Minute, answered),
			claimedAt(jobsQueue, "s", 4, 1, 0, "t1"), claimedAt(jobsQueue, "s", 5, 1, 0, "t2"))},
		{"a start past its window is a new run", true, queueOps(
			startedRun("s", 1, 0, answered), tick(31*time.Second), startedRun("s", 2, 0, answered),
			claimedAt(jobsQueue, "s", 4, 1, 31*time.Second, "t1"), claimedAt(jobsQueue, "s", 5, 1, 31*time.Second, "t2"))},
		{"two starts share a number", false, queueOps(
			startedRun("s", 1, 0, answered), startedRun("r", 2, 0, answered),
			claimedAt(jobsQueue, "r", 4, 1, 0, "t1"), claimedAt(jobsQueue, "s", 4, 1, 0, "t2"))},
		{"a start's run is never zero", false, queueOps(
			startedRun("s", 1, 0, answered), claimedAt(jobsQueue, "s", 0, 1, 0, "t1"))},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := check(c.ops); got != c.ok {
				var b strings.Builder
				for _, op := range c.ops {
					fmt.Fprintf(&b, "\n  %s", describedQueueOp(op))
				}
				t.Errorf("the contract explains it: %t, want %t:%s", got, c.ok, b.String())
			}
		})
	}
}
