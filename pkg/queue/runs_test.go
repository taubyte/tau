package queue

import (
	"errors"
	"testing"
	"time"
)

// A start numbers a run, and an item is its id and its run: two runs of one id are two
// items, and what a queue remembers of one run never holds another.

func (h *harness) mustStart(t *testing.T, id, data string, until time.Time) {
	t.Helper()
	if err := h.Start(id, []byte(data), until); err != nil {
		t.Fatalf("Start(%q): %v", id, err)
	}
}

// started is the run the next claim hands out, acked.
func (h *harness) started(t *testing.T) Delivery {
	t.Helper()
	d := h.mustClaim(t)
	if err := h.Ack(d); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	return d
}

// windows is the started keys the store holds for queue build.
func (h *harness) windows(t *testing.T) []string {
	t.Helper()
	keys, err := h.store.MockCluster.Keys("queue/build/started/")
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	return keys
}

func TestAStartBeginsARunUnderANewNumber(t *testing.T) {
	h := newHarness(t, Config{})
	h.mustStart(t, "order-42", "an order", h.clock.now().Add(time.Minute))
	if d := h.started(t); d.ID != "order-42" || d.Run != 1 || string(d.Data) != "an order" {
		t.Fatalf("the first start delivered %+v", d)
	}
}

func TestAStartInsideItsWindowIsTheRunItBegan(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.mustStart(t, "order-42", "one", until)
	h.mustStart(t, "order-42", "two", until)
	if ready, _ := depthOf(t, h); ready != 1 {
		t.Fatalf("two starts in one window queued %d items", ready)
	}
	h.started(t)

	h.clock.advance(time.Minute - time.Nanosecond)
	h.mustStart(t, "order-42", "three", until)
	h.mustNotClaim(t)
}

func TestAStartPastItsWindowIsANewRun(t *testing.T) {
	for _, id := range []string{"order-42", "order/42"} {
		t.Run(id, func(t *testing.T) {
			h := newHarness(t, Config{})
			h.mustStart(t, id, "one", h.clock.now().Add(time.Minute))
			first := h.started(t)

			h.clock.advance(time.Minute)
			h.mustStart(t, id, "two", h.clock.now().Add(time.Minute))
			if d := h.started(t); d.Run == first.Run || string(d.Data) != "two" {
				t.Fatalf("a start past its window delivered %+v, after %+v", d, first)
			}
		})
	}
}

func TestARepeatedStartDoesNotStretchItsWindow(t *testing.T) {
	h := newHarness(t, Config{})
	h.mustStart(t, "order-42", "one", h.clock.now().Add(time.Minute))
	h.started(t)

	h.clock.advance(30 * time.Second)
	h.mustStart(t, "order-42", "again", h.clock.now().Add(time.Minute))
	h.mustNotClaim(t)

	h.clock.advance(30 * time.Second)
	h.mustStart(t, "order-42", "two", h.clock.now().Add(time.Minute))
	if d := h.started(t); string(d.Data) != "two" {
		t.Fatalf("a start past the first window delivered %+v", d)
	}
}

func TestARunStartsBesideAnEarlierRunStillGoing(t *testing.T) {
	h := newHarness(t, Config{})
	h.mustStart(t, "order-42", "one", h.clock.now().Add(time.Second))
	h.clock.advance(time.Second)
	h.mustStart(t, "order-42", "two", h.clock.now().Add(time.Second))
	if ready, _ := depthOf(t, h); ready != 2 {
		t.Fatalf("two runs of one id queued %d items", ready)
	}
}

func TestAStartWithNoWindowIsANewRunEachTime(t *testing.T) {
	h := newHarness(t, Config{})
	h.mustStart(t, "order-42", "one", time.Time{})
	h.mustStart(t, "order-42", "two", h.clock.now())
	if ready, _ := depthOf(t, h); ready != 2 {
		t.Fatalf("two starts with no window queued %d items", ready)
	}
	if w := h.windows(t); len(w) != 0 {
		t.Fatalf("a start with no window left %v", w)
	}
}

// begun is n runs of id started at the group's queue entry with no window, each
// claimed and acked there, as a first step takes its runs before it hands them on.
func (h *harness) begun(t *testing.T, id string, n int) []Delivery {
	t.Helper()
	entry := h.open(t, Config{Name: "entry"})
	var runs []Delivery
	for range n {
		if err := entry.Start(id, nil, time.Time{}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		d, err := entry.Claim()
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if err := entry.Ack(d); err != nil {
			t.Fatalf("Ack: %v", err)
		}
		runs = append(runs, d)
	}
	return runs
}

func TestAMarkHoldsOnlyItsOwnRun(t *testing.T) {
	h := newHarness(t, Config{})
	runs := h.begun(t, "order-42", 2)
	until := h.clock.now().Add(time.Minute)
	handOn := func(run uint64, data string) {
		t.Helper()
		if err := h.PushWith([]Item{{ID: "order-42", Run: run, Data: []byte(data), Remember: until}}); err != nil {
			t.Fatalf("PushWith: %v", err)
		}
	}
	handOn(runs[0].Run, "one")
	h.started(t)

	handOn(runs[0].Run, "one again")
	h.mustNotClaim(t)

	handOn(runs[1].Run, "two")
	if d := h.started(t); d.Run != runs[1].Run || string(d.Data) != "two" {
		t.Fatalf("a later run's hand-off delivered %+v", d)
	}
}

func TestTwoRunsOfOneIdAreTwoItems(t *testing.T) {
	h := newHarness(t, Config{})
	runs := h.begun(t, "order-42", 2)
	one, two := runs[0].Run, runs[1].Run
	if err := h.PushWith([]Item{{ID: "order-42", Run: one}, {ID: "order-42", Run: two}, {ID: "order-42", Run: one}}); err != nil {
		t.Fatalf("PushWith: %v", err)
	}
	if ready, _ := depthOf(t, h); ready != 2 {
		t.Fatalf("two runs of one id, one of them twice, queued %d items", ready)
	}
	if err := h.Push("order-42", nil); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if ready, _ := depthOf(t, h); ready != 3 {
		t.Fatalf("an item of no run beside two runs of its id queued %d items in all", ready)
	}
}

func TestRunNumbersAreTheGroupsAcrossItsQueues(t *testing.T) {
	h := newHarness(t, Config{})
	other := h.open(t, Config{Name: "other"})
	until := h.clock.now().Add(time.Minute)
	h.mustStart(t, "order-42", "here", until)
	if err := other.Start("order-42", []byte("there"), until); err != nil {
		t.Fatalf("Start: %v", err)
	}
	here := h.mustClaim(t)
	there, err := other.Claim()
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if here.Run == there.Run {
		t.Fatalf("two queues of one group gave one id the same run %d", here.Run)
	}
}

func TestSweepClosesAWindowOnlyOnceItsTimeHasCome(t *testing.T) {
	h := newHarness(t, Config{})
	h.mustStart(t, "order-42", "one", h.clock.now().Add(time.Minute))
	h.started(t)

	h.mustSweep(t)
	if w := h.windows(t); len(w) != 1 {
		t.Fatalf("a sweep inside the window left %v", w)
	}
	h.clock.advance(time.Minute)
	h.mustSweep(t)
	if w := h.windows(t); len(w) != 0 {
		t.Fatalf("a sweep past the window left %v", w)
	}
	h.mustStart(t, "order-42", "two", time.Time{})
	if d := h.started(t); d.Run != 2 {
		t.Fatalf("a start after the sweep delivered %+v", d)
	}
}

func TestAStartPastItsWindowReplacesIt(t *testing.T) {
	h := newHarness(t, Config{})
	h.mustStart(t, "order-42", "one", h.clock.now().Add(time.Minute))
	h.clock.advance(time.Minute)
	h.mustStart(t, "order-42", "two", h.clock.now().Add(time.Minute))
	if w := h.windows(t); len(w) != 1 {
		t.Fatalf("a start past its window left %v", w)
	}
	h.clock.advance(time.Minute)
	h.mustStart(t, "order-42", "three", time.Time{})
	if w := h.windows(t); len(w) != 0 {
		t.Fatalf("a start with no window past the last left %v", w)
	}
}

func TestAStartSurvivesALeaderChange(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.mustStart(t, "order-42", "one", until)
	h.started(t)

	h.store.stepDown()
	if err := h.Start("order-42", nil, until); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("Start on a follower: got %v, want ErrNotLeader", err)
	}
	h.store.NextTerm()
	h.store.lead()

	group, err := NewGroup(h.store, WithClock(h.clock.now))
	if err != nil {
		t.Fatalf("NewGroup: %v", err)
	}
	next := h.kernel.watch(h.declared, mustOpen(t, group, h.declared))
	if err := next.Start("order-42", []byte("again"), until); err != nil {
		t.Fatalf("Start on the new leader: %v", err)
	}
	if _, err := next.Claim(); !errors.Is(err, ErrNoItem) {
		t.Fatalf("Claim on the new leader: got %v, want ErrNoItem", err)
	}
	h.clock.advance(time.Minute)
	if err := next.Start("order-42", []byte("two"), time.Time{}); err != nil {
		t.Fatalf("Start on the new leader: %v", err)
	}
	if d, err := next.Claim(); err != nil || d.Run != 2 {
		t.Fatalf("Claim on the new leader: got (%+v, %v), want run 2", d, err)
	}
}

func TestAStartThatDoesNotFitStartsNothing(t *testing.T) {
	h := newHarness(t, Config{MaxBytes: 4})
	if err := h.Start("order-42", []byte("too large"), h.clock.now().Add(time.Minute)); !errors.Is(err, ErrFull) {
		t.Fatalf("Start: got %v, want ErrFull", err)
	}
	h.mustStart(t, "order-42", "fits", h.clock.now().Add(time.Minute))
	if d := h.started(t); d.Run != 1 {
		t.Fatalf("the start after a refused one delivered %+v", d)
	}
}

func TestAStartOfNoIdIsRefused(t *testing.T) {
	h := newHarness(t, Config{})
	if err := h.Start("", nil, time.Time{}); !errors.Is(err, ErrEmptyID) {
		t.Fatalf("Start: got %v, want ErrEmptyID", err)
	}
}

func TestAStartRefusesARunCounterItCannotRead(t *testing.T) {
	for _, raw := range []string{"not a number", "18446744073709551615"} {
		h := newHarness(t, Config{})
		h.store.put(runsKey, []byte(raw))
		if err := h.Start("order-42", nil, time.Time{}); !errors.Is(err, ErrCorruptRecord) {
			t.Fatalf("Start over %q: got %v, want ErrCorruptRecord", raw, err)
		}
	}
}

func TestAStartRefusesARunHeldBeforeItWasGiven(t *testing.T) {
	h := newHarness(t, Config{})
	h.store.put(newKeyspace("build").index("order-42", 1), []byte("queue/build/ready/00000000000000000001/order-42/00000000000000000001"))
	if err := h.Start("order-42", nil, time.Time{}); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("Start: got %v, want ErrCorruptRecord", err)
	}
}

func TestAStartPointingAtNoWindowHolds(t *testing.T) {
	h := newHarness(t, Config{})
	h.store.put(newKeyspace("build").start("order-42"), []byte("not a key of this queue"))
	if err := h.Queue.Start("order-42", []byte("one"), time.Time{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	h.mustNotClaim(t)
}

func TestAStartPointingAtAnotherIdsWindowHoldsAndLeavesIt(t *testing.T) {
	h := newHarness(t, Config{})
	keys := newKeyspace("build")
	other := keys.started(h.clock.now().Add(-time.Second), "order-7")
	h.store.put(other, []byte("1"))
	h.store.put(keys.start("order-42"), []byte(other))
	if err := h.Queue.Start("order-42", []byte("one"), time.Time{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	h.mustNotClaim(t)
	if _, exists := h.store.Get(other); !exists {
		t.Fatalf("a start of order-42 dropped the window of order-7")
	}
}

func TestARunKeepsItsNumberIntoTheDeadLetter(t *testing.T) {
	h := newHarness(t, Config{MaxAttempts: 1})
	dead := h.deadLetter(t)
	h.mustStart(t, "order-42", "one", time.Time{})
	if err := h.Nack(h.mustClaim(t)); err != nil {
		t.Fatalf("Nack: %v", err)
	}
	d, err := dead.Claim()
	if err != nil || d.Run != 1 {
		t.Fatalf("Claim from the dead letter: got (%+v, %v), want run 1", d, err)
	}
	if err := dead.Ack(d); err != nil {
		t.Fatalf("Ack in the dead letter: %v", err)
	}
}

func TestAnExpiredRunLeavesNoIndexBehind(t *testing.T) {
	h := newHarness(t, Config{})
	h.mustStart(t, "order-42", "one", time.Time{})
	h.clock.advance(time.Hour)
	if n, err := h.Expire(time.Minute, 0); err != nil || n != 1 {
		t.Fatalf("Expire: got (%d, %v), want one dropped", n, err)
	}
	if err := h.PushWith([]Item{{ID: "order-42", Run: 1, Data: []byte("again")}}); err != nil {
		t.Fatalf("PushWith: %v", err)
	}
	if d := h.started(t); d.Run != 1 || string(d.Data) != "again" {
		t.Fatalf("a hand-off of an expired run delivered %+v", d)
	}
}
