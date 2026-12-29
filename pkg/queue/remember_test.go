package queue

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/pkg/raft"
)

// pushHandedOn pushes id as a producer handing on the id of a delivery that can
// still come back to it until until.
func (h *harness) pushHandedOn(t *testing.T, id, data string, until time.Time) {
	t.Helper()
	if err := h.PushWith([]Item{{ID: id, Data: []byte(data), Remember: until}}); err != nil {
		t.Fatalf("Push(%q): %v", id, err)
	}
}

// handedOnAndAcked is id pushed to be remembered until until, claimed and acked.
func (h *harness) handedOnAndAcked(t *testing.T, id string, until time.Time) Delivery {
	t.Helper()
	h.pushHandedOn(t, id, "one", until)
	d := h.mustClaim(t)
	if err := h.Ack(d); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	return d
}

func (h *harness) mustSweep(t *testing.T) {
	t.Helper()
	if err := h.Sweep(); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
}

// marks is the done keys the store holds for queue build.
func (h *harness) marks(t *testing.T) []string {
	t.Helper()
	keys, err := h.store.MockCluster.Keys("queue/build/done/")
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	return keys
}

func TestAnIdHandedOnIsHeldPastItsAck(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Hour)
	h.pushHandedOn(t, "run-42", "one", until)
	if err := h.Ack(h.mustClaim(t)); err != nil {
		t.Fatalf("Ack: %v", err)
	}

	h.clock.advance(time.Minute)
	h.pushHandedOn(t, "run-42", "again", until)
	h.mustNotClaim(t)
}

func TestAnAckedIdIsNewAgainOnceItsTimeHasCome(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.handedOnAndAcked(t, "run-42", until)

	h.clock.advance(time.Minute)
	h.mustPush(t, "run-42", "two")
	if d := h.mustClaim(t); string(d.Data) != "two" || d.Attempt != 1 {
		t.Fatalf("claim: got (%q, attempt %d), want (two, attempt 1)", d.Data, d.Attempt)
	}
	if marks := h.marks(t); len(marks) != 0 {
		t.Fatalf("the push that took the id again left its mark behind: %v", marks)
	}
}

func TestAnIdIsRememberedUntilItsTimeAndNotAfter(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.handedOnAndAcked(t, "run-42", until)

	h.clock.advance(time.Minute - time.Nanosecond)
	h.mustPush(t, "run-42", "two")
	h.mustNotClaim(t)

	h.clock.advance(time.Nanosecond)
	h.mustPush(t, "run-42", "two")
	h.mustClaim(t)
}

func TestAnAckPastTheTimeToRememberLeavesNothing(t *testing.T) {
	h := newHarness(t, Config{VisibilityTimeout: time.Hour})
	until := h.clock.now().Add(time.Minute)
	h.pushHandedOn(t, "run-42", "one", until)
	d := h.mustClaim(t)

	h.clock.advance(time.Minute)
	if err := h.Ack(d); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	if marks := h.marks(t); len(marks) != 0 {
		t.Fatalf("an ack after the time to remember left %v", marks)
	}
	h.mustPush(t, "run-42", "two")
	h.mustClaim(t)
}

func TestARememberedIdHoldsNoItem(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.handedOnAndAcked(t, "run-42", h.clock.now().Add(time.Hour))

	if ready, claimed := depthOf(t, h); ready != 0 || claimed != 0 {
		t.Fatalf("depth: got (%d, %d), want (0, 0)", ready, claimed)
	}
	if held := h.Held(); held != 0 {
		t.Fatalf("held: got %d bytes, want 0", held)
	}
	for name, call := range map[string]func() error{
		"Ack":    func() error { return h.Ack(d) },
		"Nack":   func() error { return h.Nack(d) },
		"Remove": func() error { return h.Remove("run-42") },
	} {
		if err := call(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s of a remembered id: got %v, want ErrNotFound", name, err)
		}
	}
}

func TestSweepForgetsOnlyWhatsTimeHasCome(t *testing.T) {
	h := newHarness(t, Config{})
	now := h.clock.now()
	h.handedOnAndAcked(t, "soon", now.Add(time.Minute))
	h.handedOnAndAcked(t, "later", now.Add(time.Hour))

	h.clock.advance(time.Minute)
	h.mustSweep(t)

	marks := h.marks(t)
	if len(marks) != 1 || !strings.HasSuffix(marks[0], "/later") {
		t.Fatalf("marks after the sweep: %v, want only later's", marks)
	}
	if _, indexed := h.store.MockCluster.Get("queue/build/index/soon"); indexed {
		t.Fatal("the sweep left the forgotten id indexed")
	}
	h.pushHandedOn(t, "later", "again", now.Add(time.Hour))
	h.mustNotClaim(t)
}

func TestSweepForgetsAPileInModestEntries(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Minute)
	const pile = 2*forgetPerEntry + 3
	for i := range pile {
		h.handedOnAndAcked(t, "run-"+string(rune('a'+i%26))+strings.Repeat("x", i/26), until)
	}
	if marks := h.marks(t); len(marks) != pile {
		t.Fatalf("marks: got %d, want %d", len(marks), pile)
	}

	h.clock.advance(time.Minute)
	var entries int
	h.store.onBatch(func() { entries++ })
	h.mustSweep(t)
	if marks := h.marks(t); len(marks) != 0 {
		t.Fatalf("%d marks outlived their sweep", len(marks))
	}
	if entries != 3 {
		t.Fatalf("the sweep wrote %d entries, want 3", entries)
	}
}

func TestASweepThatFailsPartwayLeavesTheRestForTheNext(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Minute)
	for i := range forgetPerEntry + 1 {
		h.handedOnAndAcked(t, "run-"+strings.Repeat("x", i+1), until)
	}
	h.clock.advance(time.Minute)

	// The hook runs as the first entry lands, so the second is the one refused.
	h.store.onBatch(func() { h.store.failBatches(errFault) })
	if err := h.Sweep(); !errors.Is(err, errFault) {
		t.Fatalf("Sweep: got %v, want the store's failure", err)
	}
	if marks := h.marks(t); len(marks) != 1 {
		t.Fatalf("marks after the first entry: got %d, want 1", len(marks))
	}

	h.store.onBatch(nil)
	h.store.failBatches(nil)
	h.mustSweep(t)
	if marks := h.marks(t); len(marks) != 0 {
		t.Fatalf("%d marks outlived the second sweep", len(marks))
	}
}

func TestSweepReportsAStoreItCannotList(t *testing.T) {
	h := newHarness(t, Config{})
	h.handedOnAndAcked(t, "run-42", h.clock.now().Add(time.Minute))
	h.clock.advance(time.Hour)

	calls := 0
	h.store.onBatch(func() { calls++ })
	h.store.failKeys(errFault)
	if err := h.Sweep(); !errors.Is(err, errFault) {
		t.Fatalf("Sweep: got %v, want the store's failure", err)
	}
	if calls != 0 {
		t.Fatalf("a sweep that could not list wrote %d entries", calls)
	}
}

func TestSweepReportsAForeignDoneKey(t *testing.T) {
	h := newHarness(t, Config{})
	h.store.put("queue/build/done/not-a-time/run-42", []byte("run-42"))
	if err := h.Sweep(); !errors.Is(err, ErrForeignKey) {
		t.Fatalf("Sweep: got %v, want ErrForeignKey", err)
	}
}

// A mark whose index has since moved on is dropped without touching the index: the
// store as a fault elsewhere could leave it.
func TestSweepLeavesAnIndexItNoLongerOwns(t *testing.T) {
	h := newHarness(t, Config{})
	stale := "queue/build/done/" + stampAt(h.clock.now()) + "/run-42"
	h.store.put(stale, []byte("run-42"))
	h.store.put("queue/build/done/"+stampAt(h.clock.now())+"/gone", []byte("gone"))
	h.mustPush(t, "run-42", "live")

	h.clock.advance(time.Second)
	h.mustSweep(t)
	if _, ok := h.store.MockCluster.Get(stale); ok {
		t.Fatal("the sweep kept a mark whose time had come")
	}
	if d := h.mustClaim(t); string(d.Data) != "live" {
		t.Fatalf("claim: got %q, want the live item", d.Data)
	}
}

func TestAPushKeepsAnIdItsIndexPointsAtUnreadably(t *testing.T) {
	h := newHarness(t, Config{})
	h.store.put("queue/build/index/run-42", []byte("queue/build/done/garbled/run-42"))
	if err := h.Queue.Push("run-42", []byte("one")); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if ready, _ := depthOf(t, h); ready != 0 {
		t.Fatalf("ready: got %d, want a push of an id the index names to be a no-op", ready)
	}
}

func TestAStaleAckOfAnIdTakenAgainIsRefused(t *testing.T) {
	h := newHarness(t, Config{})
	first := h.handedOnAndAcked(t, "run-42", h.clock.now().Add(time.Minute))
	h.clock.advance(time.Minute)
	h.mustPush(t, "run-42", "two")
	h.mustClaim(t)

	if err := h.Ack(first); !errors.Is(err, ErrStaleDelivery) {
		t.Fatalf("Ack of the first delivery: got %v, want ErrStaleDelivery", err)
	}
}

func TestATimeToRememberSurvivesRedelivery(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Hour)
	h.pushHandedOn(t, "run-42", "one", until)
	if err := h.Nack(h.mustClaim(t)); err != nil {
		t.Fatalf("Nack: %v", err)
	}
	if err := h.Ack(h.mustClaim(t)); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	h.mustPush(t, "run-42", "again")
	h.mustNotClaim(t)
}

// The dead letter takes an exhausted item over an id it remembers no longer, and
// keeps the one it still remembers.
func TestTheDeadLetterTakesAnIdItNoLongerRemembers(t *testing.T) {
	h := newHarness(t, Config{MaxAttempts: 1})
	dead := h.deadLetter(t)
	now := h.clock.now()
	if err := dead.PushWith([]Item{
		{ID: "lapsed", Data: []byte("x"), Remember: now.Add(time.Minute)},
		{ID: "held", Data: []byte("x"), Remember: now.Add(time.Hour)},
	}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	for range 2 {
		d, err := dead.Claim()
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if err := dead.Ack(d); err != nil {
			t.Fatalf("Ack: %v", err)
		}
	}

	h.clock.advance(time.Minute)
	h.mustPush(t, "lapsed", "buried")
	h.mustPush(t, "held", "buried")
	h.mustNack(t)
	h.mustNack(t)

	if ready, _ := depthOf(t, dead); ready != 1 {
		t.Fatalf("dead letter: got %d ready, want the lapsed id alone", ready)
	}
	if d, err := dead.Claim(); err != nil || d.ID != "lapsed" {
		t.Fatalf("dead letter claim: got (%q, %v), want lapsed", d.ID, err)
	}
}

// restoredFrom is a group over a store holding what h's store holds, as a member
// restored from a snapshot holds it: a queue's state is its keys and nothing else,
// so a copy of them is what a restore gives the state machine.
func restoredFrom(t *testing.T, h *harness) (*Queue, *fakeStore) {
	t.Helper()
	keys, err := h.store.MockCluster.Keys("")
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	store := newStore()
	var ops []raft.BatchOp
	for _, key := range keys {
		value, _ := h.store.MockCluster.Get(key)
		ops = append(ops, set(key, value))
	}
	if err := store.MockCluster.Batch(ops, time.Second); err != nil {
		t.Fatalf("Batch: %v", err)
	}
	group, err := NewGroup(store, WithClock(h.clock.now))
	if err != nil {
		t.Fatalf("NewGroup: %v", err)
	}
	q, err := group.Open(h.Config())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return q, store
}

func TestARememberedIdSurvivesASnapshotAndRestore(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.handedOnAndAcked(t, "run-42", until)

	q, _ := restoredFrom(t, h)
	if err := q.Push("run-42", []byte("again")); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if _, err := q.Claim(); !errors.Is(err, ErrNoItem) {
		t.Fatalf("Claim on the restored member: got %v, want ErrNoItem", err)
	}

	h.clock.advance(time.Minute)
	if err := q.Sweep(); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if err := q.Push("run-42", []byte("two")); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if d, err := q.Claim(); err != nil || string(d.Data) != "two" {
		t.Fatalf("Claim after the time to remember: got (%q, %v), want two", d.Data, err)
	}
}

func TestARememberedIdSurvivesALeaderChange(t *testing.T) {
	h := newHarness(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.handedOnAndAcked(t, "run-42", until)

	h.store.stepDown()
	if err := h.Push("run-42", []byte("again")); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("Push on a follower: got %v, want ErrNotLeader", err)
	}
	h.store.NextTerm()
	h.store.lead()

	group, err := NewGroup(h.store, WithClock(h.clock.now))
	if err != nil {
		t.Fatalf("NewGroup: %v", err)
	}
	next := h.kernel.watch(h.declared, mustOpen(t, group, h.declared))
	if err := next.Push("run-42", []byte("again")); err != nil {
		t.Fatalf("Push on the new leader: %v", err)
	}
	if _, err := next.Claim(); !errors.Is(err, ErrNoItem) {
		t.Fatalf("Claim on the new leader: got %v, want ErrNoItem", err)
	}

	h.clock.advance(time.Minute)
	if err := next.Sweep(); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if marks := h.marks(t); len(marks) != 0 {
		t.Fatalf("the new leader's sweep kept %v", marks)
	}
}

func mustOpen(t *testing.T, g *Group, cfg Config) *Queue {
	t.Helper()
	q, err := g.Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return q
}

func TestTheHorizonCoversEveryAttemptLeft(t *testing.T) {
	deadline := time.Unix(1000, 0)
	for name, tc := range map[string]struct {
		cfg     Config
		attempt uint32
		want    time.Time
	}{
		"no retry interval": {
			cfg:     Config{VisibilityTimeout: 10 * time.Second, MaxAttempts: 3},
			attempt: 1, want: deadline.Add(20 * time.Second),
		},
		"a growing delay bounded by its last": {
			cfg:     Config{VisibilityTimeout: 10 * time.Second, MaxAttempts: 3, RetryInterval: time.Second, RetryFactor: 2},
			attempt: 1, want: deadline.Add(2 * (10*time.Second + 2*time.Second)),
		},
		"a shrinking delay bounded by its first": {
			cfg:     Config{VisibilityTimeout: 10 * time.Second, MaxAttempts: 4, RetryInterval: 8 * time.Second, RetryFactor: 0.5},
			attempt: 2, want: deadline.Add(2 * (10*time.Second + 4*time.Second)),
		},
		"a capped delay": {
			cfg:     Config{VisibilityTimeout: time.Second, MaxAttempts: 10, RetryInterval: time.Second, RetryFactor: 10, RetryCeiling: time.Minute},
			attempt: 8, want: deadline.Add(2 * (time.Second + time.Minute)),
		},
		"the last attempt": {
			cfg:     Config{VisibilityTimeout: time.Second, MaxAttempts: 3},
			attempt: 3, want: deadline,
		},
		"past the attempts a smaller budget allows": {
			cfg:     Config{VisibilityTimeout: time.Second, MaxAttempts: 3},
			attempt: 7, want: deadline,
		},
		"an uncapped delay held at the end of time": {
			cfg:     Config{VisibilityTimeout: time.Second, MaxAttempts: math.MaxUint32, RetryInterval: time.Second, RetryFactor: 2},
			attempt: 1, want: time.Unix(0, math.MaxInt64),
		},
		"a long budget held at the end of time": {
			cfg:     Config{VisibilityTimeout: time.Hour, MaxAttempts: math.MaxUint32},
			attempt: 1, want: time.Unix(0, math.MaxInt64),
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := horizon(tc.cfg, tc.attempt, deadline); !got.Equal(tc.want) {
				t.Fatalf("horizon: got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAClaimCarriesItsHorizon(t *testing.T) {
	h := newHarness(t, Config{VisibilityTimeout: 10 * time.Second, MaxAttempts: 3})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	if want := d.Deadline.Add(20 * time.Second); !d.Horizon.Equal(want) {
		t.Fatalf("horizon: got %v, want %v", d.Horizon, want)
	}
}

func TestATimeIsStoredWithinWhatAStampCanSay(t *testing.T) {
	for name, tc := range map[string]struct {
		at   time.Time
		want int64
	}{
		"no time":           {time.Time{}, 0},
		"before the epoch":  {time.Unix(-5, 0), 0},
		"an ordinary time":  {time.Unix(0, 42), 42},
		"past the last one": {time.Unix(math.MaxInt64/int64(time.Second)+1, 0), math.MaxInt64},
	} {
		t.Run(name, func(t *testing.T) {
			if got := unixNanos(tc.at); got != tc.want {
				t.Fatalf("unixNanos: got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestSaturatingArithmeticHoldsAtTheLongestDuration(t *testing.T) {
	if got := sumClamped(maxDuration-1, 2); got != maxDuration {
		t.Fatalf("sumClamped: got %d", got)
	}
	if got := sumClamped(time.Second, time.Second); got != 2*time.Second {
		t.Fatalf("sumClamped: got %v", got)
	}
	if got := timesClamped(maxDuration/2, 3); got != maxDuration {
		t.Fatalf("timesClamped: got %d", got)
	}
	if got := timesClamped(0, math.MaxUint32); got != 0 {
		t.Fatalf("timesClamped: got %d", got)
	}
}
