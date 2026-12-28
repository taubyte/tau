// Package linearizable checks a recorded history of concurrent calls against a
// sequential model: whether there is one order of the calls, consistent with real
// time, in which the model gives every reply the calls saw. It is for tests.
//
// The search is Wing and Gong's, with Lowe's memoisation: linearize a call whose
// invocation is pending, backtrack when a call returned before it could be, and
// never revisit a (state, set of calls linearized) pair already explored.
package linearizable

import (
	"cmp"
	"math"
	"slices"
	"sync"
	"sync/atomic"
)

// Model is a sequential object: the state it starts in, and whether a call with
// input in may return out from state s, with the state it leaves.
type Model[S comparable, I, O any] interface {
	Init() S
	Step(s S, in I, out O) (S, bool)
}

// Keyed is a model whose calls on different keys never touch each other's state: a
// history of it is linearizable when each key's is.
type Keyed[K, S comparable, I, O any] interface {
	Model[S, I, O]
	Key(in I) K
}

// Never is the return time of a call whose return was never seen: it may take
// effect at any moment after it was called, or not at all.
const Never int64 = math.MaxInt64

// Op is one call: what it was asked and returned, and when it was called and
// returned, on one clock. Return is never before Call.
type Op[I, O any] struct {
	In     I
	Out    O
	Call   int64
	Return int64
}

// Result is a history's verdict. Order is, when it is linearizable, the calls in an
// order that explains every reply; otherwise the longest such order found for some
// of them. Each is an index into the history checked.
type Result struct {
	Linearizable bool
	Order        []int
}

// entry is a call's invocation or its return, in a list linked by index.
type entry struct {
	op         int32
	ret        bool
	match      int32
	prev, next int32
	at         int64
}

const none = -1

// Check is whether history is linearizable under m.
func Check[S comparable, I, O any](m Model[S, I, O], history []Op[I, O]) Result {
	n := len(history)
	es := make([]entry, 0, 2*n+1)
	es = append(es, entry{op: none, prev: none, next: none, at: math.MinInt64})
	for i, op := range history {
		es = append(es, entry{op: int32(i), at: op.Call}, entry{op: int32(i), ret: true, at: op.Return})
	}
	// Invocations before returns at one moment: calls that touch are concurrent.
	slices.SortStableFunc(es[1:], func(a, b entry) int {
		if c := cmp.Compare(a.at, b.at); c != 0 {
			return c
		}
		switch {
		case a.ret == b.ret:
			return 0
		case a.ret:
			return 1
		}
		return -1
	})
	calls := make([]int32, n)
	for i := range es {
		es[i].prev, es[i].next = int32(i-1), int32(i+1)
		if i > 0 && !es[i].ret {
			calls[es[i].op] = int32(i)
		}
	}
	es[len(es)-1].next = none
	for i := 1; i < len(es); i++ {
		if es[i].ret {
			es[calls[es[i].op]].match = int32(i)
		}
	}

	type frame struct {
		at    int32
		state S
	}
	var (
		state   = m.Init()
		done    = make([]uint64, (n+63)/64)
		key     = make([]byte, 8*len(done))
		seen    = map[S]map[string]struct{}{}
		stack   []frame
		longest []int
	)
	e := es[0].next
	for es[0].next != none {
		if !es[e].ret {
			op := es[e].op
			next, ok := m.Step(state, history[op].In, history[op].Out)
			if ok {
				done[op/64] |= 1 << (op % 64)
				if remember(seen, next, done, key) {
					stack = append(stack, frame{at: e, state: state})
					if len(stack) > len(longest) {
						longest = longest[:0]
						for _, f := range stack {
							longest = append(longest, int(es[f.at].op))
						}
					}
					state = next
					lift(es, e)
					e = es[0].next
					continue
				}
				done[op/64] &^= 1 << (op % 64)
			}
			e = es[e].next
			continue
		}
		// A call returned before it could be linearized: undo the last one.
		if len(stack) == 0 {
			return Result{Order: longest}
		}
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		state = f.state
		op := es[f.at].op
		done[op/64] &^= 1 << (op % 64)
		unlift(es, f.at)
		e = es[f.at].next
	}
	order := make([]int, len(stack))
	for i, f := range stack {
		order[i] = int(es[f.at].op)
	}
	return Result{Linearizable: true, Order: order}
}

// remember records (s, done) as explored, saying whether it was new.
func remember[S comparable](seen map[S]map[string]struct{}, s S, done []uint64, key []byte) bool {
	for i, w := range done {
		for b := range 8 {
			key[8*i+b] = byte(w >> (8 * b))
		}
	}
	at, ok := seen[s]
	if !ok {
		at = map[string]struct{}{}
		seen[s] = at
	}
	if _, ok := at[string(key)]; ok {
		return false
	}
	at[string(key)] = struct{}{}
	return true
}

// lift takes a call's invocation and its return out of the list.
func lift(es []entry, at int32) {
	e := &es[at]
	es[e.prev].next = e.next
	if e.next != none {
		es[e.next].prev = e.prev
	}
	r := &es[e.match]
	es[r.prev].next = r.next
	if r.next != none {
		es[r.next].prev = r.prev
	}
}

// unlift puts back what lift took out, in the reverse order.
func unlift(es []entry, at int32) {
	e := &es[at]
	r := &es[e.match]
	es[r.prev].next = e.match
	if r.next != none {
		es[r.next].prev = e.match
	}
	es[e.prev].next = at
	if e.next != none {
		es[e.next].prev = at
	}
}

// Failed is a key whose history is not linearizable, with its verdict; Order indexes
// the whole history.
type Failed[K comparable] struct {
	Key K
	Result
}

// CheckKeyed checks each key's calls on their own, answering every key that is not
// linearizable, in the order its first call was made.
func CheckKeyed[K, S comparable, I, O any](m Keyed[K, S, I, O], history []Op[I, O]) []Failed[K] {
	var keys []K
	byKey := map[K][]int{}
	for i, op := range history {
		k := m.Key(op.In)
		if _, ok := byKey[k]; !ok {
			keys = append(keys, k)
		}
		byKey[k] = append(byKey[k], i)
	}
	var failed []Failed[K]
	for _, k := range keys {
		at := byKey[k]
		part := make([]Op[I, O], len(at))
		for i, j := range at {
			part[i] = history[j]
		}
		r := Check[S, I, O](m, part)
		if r.Linearizable {
			continue
		}
		for i, j := range r.Order {
			r.Order[i] = at[j]
		}
		failed = append(failed, Failed[K]{Key: k, Result: r})
	}
	return failed
}

// History records calls as they are made and return, on one clock: a call that
// returned before another was made is ordered before it.
type History[I, O any] struct {
	clock atomic.Int64

	mu  sync.Mutex
	ops []Op[I, O]
}

// Call is one call made and not yet returned.
type Call[I, O any] struct {
	h  *History[I, O]
	in I
	at int64
}

// Call records a call with input in being made.
func (h *History[I, O]) Call(in I) Call[I, O] {
	return Call[I, O]{h: h, in: in, at: h.clock.Add(1)}
}

// Return records the call returning out.
func (c Call[I, O]) Return(out O) {
	c.h.add(Op[I, O]{In: c.in, Out: out, Call: c.at, Return: c.h.clock.Add(1)})
}

// Lost records a call whose effect is unknown: it failed in a way that leaves open
// whether it took effect. out is what the model reads as unknown.
func (c Call[I, O]) Lost(out O) { c.h.add(Op[I, O]{In: c.in, Out: out, Call: c.at, Return: Never}) }

func (h *History[I, O]) add(op Op[I, O]) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ops = append(h.ops, op)
}

// Ops is every call recorded so far.
func (h *History[I, O]) Ops() []Op[I, O] {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ops)
}
