package queue

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/pkg/raft"
)

// refused is a testing.TB that keeps the first thing the kernel refused rather than
// failing on it.
type refused struct {
	testing.TB
	said string
}

func (r *refused) Errorf(format string, args ...any) {
	if r.said == "" {
		r.said = fmt.Sprintf(format, args...)
	}
}

func (r *refused) saw(t *testing.T, want string) {
	t.Helper()
	if !strings.Contains(r.said, want) {
		t.Fatalf("the kernel said %q, want it to refuse with %q", r.said, want)
	}
}

func (r *refused) quiet(t *testing.T) {
	t.Helper()
	if r.said != "" {
		t.Fatalf("the kernel refused a queue that kept its promises: %s", r.said)
	}
}

// kernelUnder is a harness whose kernel refuses into what it returns rather than
// failing the test.
func kernelUnder(t *testing.T, cfg Config) (*harness, *refused) {
	h := newHarness(t, cfg)
	r := &refused{TB: t}
	h.kernel.t = r
	return h, r
}

// write lands ops as one entry no call of the queue made: the store left as a broken
// queue would leave it.
func (h *harness) write(t *testing.T, ops ...raft.BatchOp) {
	t.Helper()
	if err := h.store.Batch(ops, time.Second); err != nil {
		t.Fatalf("Batch: %v", err)
	}
}

func encoded(t *testing.T, r record) []byte {
	t.Helper()
	value, err := r.encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return value
}

func stampAt(at time.Time) string { return fmt.Sprintf("%020d", at.UnixNano()) }

// place writes rec under key in queue build, with its index and the bytes the queue
// says it holds, once the keys gone are deleted.
func (h *harness) place(t *testing.T, key string, rec record, held int, gone ...string) {
	t.Helper()
	var ops []raft.BatchOp
	for _, g := range gone {
		ops = append(ops, del(g))
	}
	ops = append(ops,
		set(key, encoded(t, rec)),
		set("queue/build/index/"+rec.ID, []byte(key)),
		set("queue/build/held", []byte(strconv.Itoa(held))))
	h.write(t, ops...)
}

func (h *harness) mustNack(t *testing.T) {
	t.Helper()
	if err := h.Nack(h.mustClaim(t)); err != nil {
		t.Fatalf("Nack: %v", err)
	}
}

func readyKey(at time.Time) string   { return "queue/build/ready/" + stampAt(at) + "/job" }
func claimedKey(at time.Time) string { return "queue/build/claimed/" + stampAt(at) + "/job" }

type unlistable struct{}

func (unlistable) Get(string) ([]byte, bool) { return nil, false }

func (unlistable) Keys(string) ([]string, error) { return nil, errors.New("the store is down") }

// The kernel's rules, each shown a store a queue that broke it would leave, or an
// answer one would give.

func TestTheKernelRefusesAnItemNobodyPushed(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	key := "queue/build/ready/" + stampAt(h.clock.now()) + "/job"
	h.write(t,
		set(key, encoded(t, record{ID: "job", Data: []byte("x"), DeliverAt: h.clock.now().UnixNano()})),
		set("queue/build/index/job", []byte(key)),
		set("queue/build/held", []byte("1")))
	r.saw(t, `{build job} arrived with no push of it in flight`)
}

func TestTheKernelRefusesAPushReadyBeforeItsDelay(t *testing.T) {
	h, r := kernelUnder(t, Config{Delay: time.Minute})
	now := h.clock.now()
	h.kernel.beforePush(h.declared, []Item{{ID: "job", Data: []byte("one")}})
	h.place(t, readyKey(now), record{ID: "job", Data: []byte("one"), DeliverAt: now.UnixNano()}, 3)
	r.saw(t, `{build job} was pushed ready at `+strconv.FormatInt(now.UnixNano(), 10)+`, not after its delay`)
}

func TestTheKernelRefusesAnItemHeldTwice(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	r.quiet(t)
	later := h.clock.now().Add(time.Second)
	h.write(t, set("queue/build/ready/"+stampAt(later)+"/job",
		encoded(t, record{ID: "job", Data: []byte("one"), DeliverAt: later.UnixNano()})))
	r.saw(t, `{build job} is held twice`)
}

func TestTheKernelRefusesAnIndexThatNamesTheWrongPlace(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	h.write(t, del("queue/build/index/job"))
	r.saw(t, `{build job} is held under "queue/build/ready/`)

	r.said = ""
	h.write(t,
		set("queue/build/index/job", []byte("queue/build/ready/"+stampAt(h.clock.now())+"/job")),
		set("queue/build/index/gone", []byte("queue/build/ready/00000000000000000001/gone")))
	r.saw(t, `{build gone} is indexed at`)
}

func TestTheKernelRefusesWhatAQueueSaysItHolds(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	h.write(t, set("queue/build/held", []byte("2")))
	r.saw(t, `queue "build" says it holds 2 bytes and its items hold 3`)
}

func TestTheKernelRefusesARecordItsKeyDisagreesWith(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	key := "queue/build/ready/" + stampAt(h.clock.now()) + "/job"
	h.write(t, set(key, encoded(t, record{ID: "other", Data: []byte("x"), DeliverAt: h.clock.now().UnixNano()})))
	r.saw(t, `holds the record of "other"`)
}

func TestTheKernelRefusesAClaimNobodyAskedFor(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	now := h.clock.now()
	deadline := now.Add(time.Minute)
	claimed := "queue/build/claimed/" + stampAt(deadline) + "/job"
	h.write(t,
		del("queue/build/ready/"+stampAt(now)+"/job"),
		set(claimed, encoded(t, record{ID: "job", Data: []byte("one"), Attempts: 1, Deadline: deadline.UnixNano(), Token: "t"})),
		set("queue/build/index/job", []byte(claimed)))
	r.saw(t, `{build job} was claimed with no Claim on "build" in flight`)
}

func TestTheKernelRefusesAClaimTakenBackBeforeItsDeadline(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	r.quiet(t)

	now := h.clock.now()
	ready := "queue/build/ready/" + stampAt(now) + "/job"
	h.write(t,
		del("queue/build/claimed/"+stampAt(d.Deadline)+"/job"),
		set(ready, encoded(t, record{ID: "job", Data: []byte("one"), Attempts: 1, DeliverAt: now.UnixNano()})),
		set("queue/build/index/job", []byte(ready)))
	r.saw(t, `{build job} was taken from its claim`)
}

func TestTheKernelRefusesAClaimThatEndsUnacknowledged(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	h.write(t,
		del("queue/build/claimed/"+stampAt(d.Deadline)+"/job"),
		del("queue/build/index/job"),
		set("queue/build/held", []byte("0")))
	r.saw(t, `{build job} left its claim`)
}

func TestTheKernelRefusesADeliveryPastTheLastAttempt(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxAttempts: 1})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	h.clock.advance(time.Hour)
	r.quiet(t)

	// The claim expired with its one attempt spent; the item comes back to be
	// delivered again.
	now := h.clock.now()
	ready := "queue/build/ready/" + stampAt(now) + "/job"
	h.write(t,
		del("queue/build/claimed/"+stampAt(d.Deadline)+"/job"),
		set(ready, encoded(t, record{ID: "job", Data: []byte("one"), Attempts: 1, DeliverAt: now.UnixNano()})),
		set("queue/build/index/job", []byte(ready)))
	r.saw(t, `{build job} spent its 1 attempts and came back ready`)

	r.said = ""
	h.write(t, set(ready, encoded(t, record{ID: "job", Data: []byte("one"), Attempts: 2, DeliverAt: now.UnixNano()})))
	r.saw(t, `was delivered 2 times, past its 1 attempts`)
}

func TestTheKernelRefusesAnExhaustedItemTheDeadLetterNeverGets(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxAttempts: 1})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	h.clock.advance(time.Hour)
	h.write(t,
		del("queue/build/claimed/"+stampAt(d.Deadline)+"/job"),
		del("queue/build/index/job"),
		set("queue/build/held", []byte("0")))
	r.saw(t, `{build job} spent its 1 attempts and is not in the dead letter "build/dead"`)
}

func TestTheKernelRefusesAReadyItemThatVanishes(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	h.write(t,
		del("queue/build/ready/"+stampAt(h.clock.now())+"/job"),
		del("queue/build/index/job"),
		set("queue/build/held", []byte("0")))
	r.saw(t, `{build job} left ready with no Remove, Expire or Retire in flight`)
}

// badKey is one key a queue that broke the layout would write, and what the kernel
// says of it.
type badKey struct {
	key   string
	value []byte
	want  string
}

func TestTheKernelRefusesWhatTheLayoutDoesNotDescribe(t *testing.T) {
	at := stampAt(newClock().now())
	rec := encoded(t, record{ID: "job", Data: []byte("x"), DeliverAt: newClock().now().UnixNano()})
	for _, bad := range []badKey{
		{"queue/build", []byte("1"), `"queue/build" is not a key of the layout`},
		{"queue/build/other", []byte("1"), `"queue/build/other" is not a key of the layout`},
		{"queue/%zz/held", []byte("1"), `"queue/%zz/held" names no queue`},
		{"queue/build/held", []byte("many"), `"queue/build/held" holds "many", not a size`},
		{"queue/build/index/%zz", []byte("x"), `"queue/build/index/%zz" names no id`},
		{"queue/build/ready/12/job", rec, `"queue/build/ready/12/job" has no time in it`},
		{"queue/build/ready/" + at + "/%zz", rec, `names no id`},
		{"queue/build/ready/" + at + "/job", []byte{0xff}, `holds no record`},
	} {
		t.Run(bad.key, func(t *testing.T) {
			h, r := kernelUnder(t, Config{})
			h.write(t, set(bad.key, bad.value))
			r.saw(t, bad.want)
		})
	}
}

func TestTheKernelRefusesAStoreItCannotList(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.kernel.writing()
	h.kernel.wrote(unlistable{})
	r.saw(t, `the store cannot be listed: the store is down`)
}

func TestTheKernelRefusesAQueueThatSaysNothingOfWhatItHolds(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	h.write(t, del("queue/build/held"))
	r.saw(t, `queue "build" says nothing of what it holds and its items hold 3`)
}

func TestTheKernelRefusesARecordItsKeyDoesNotTime(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	now := h.clock.now()
	h.write(t, set(readyKey(now), encoded(t, record{ID: "job", Data: []byte("x"), DeliverAt: now.UnixNano() + 1})))
	r.saw(t, `is ready at `+strconv.FormatInt(now.UnixNano()+1, 10))

	r.said = ""
	deadline := now.Add(time.Minute)
	h.write(t, del(readyKey(now)), set(claimedKey(deadline), encoded(t, record{ID: "job", Data: []byte("x"), Attempts: 1, Deadline: deadline.UnixNano()})))
	r.saw(t, `is claimed until `+strconv.FormatInt(deadline.UnixNano(), 10)+` with token ""`)
}

func TestTheKernelRefusesAnArrivalAlreadyUnderWay(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	now := h.clock.now()
	h.place(t, readyKey(now), record{ID: "job", Data: []byte("x"), Attempts: 2, DeliverAt: now.UnixNano()}, 1)
	r.saw(t, `{build job} arrived at "`+readyKey(now)+`" with 2 attempts`)

	h2, r2 := kernelUnder(t, Config{})
	deadline := now.Add(time.Minute)
	h2.place(t, claimedKey(deadline), record{ID: "job", Data: []byte("x"), Attempts: 1, Deadline: deadline.UnixNano(), Token: "t"}, 1)
	r2.saw(t, `{build job} arrived at "`+claimedKey(deadline)+`" with 1 attempts`)
}

func TestTheKernelRefusesAPushPastTheBound(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxBytes: 4})
	now := h.clock.now()
	h.kernel.beforePush(h.declared, []Item{{ID: "job", Data: []byte("hello")}})
	h.place(t, readyKey(now), record{ID: "job", Data: []byte("hello"), DeliverAt: now.UnixNano()}, 5)
	r.saw(t, `a push took queue "build" from 0 to 5 bytes, past its bound of 4`)
}

// A push up to the bound is taken, and a burial is no push: the bound refuses only
// pushes, so a bounded dead letter may be buried past it.
func TestTheKernelLetsABoundBeReachedAndABurialPassIt(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxBytes: 4, MaxAttempts: 1, VisibilityTimeout: time.Second})
	dead := h.open(t, Config{Name: "build/dead", MaxBytes: 1})
	h.mustPush(t, "job", "four")
	h.mustClaim(t)
	h.clock.advance(time.Hour)
	if err := h.Sweep(); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	mustHold(t, dead.Queue, 4)
	r.quiet(t)
}

func TestTheKernelRefusesAQueueThatMisreadsItsConfig(t *testing.T) {
	right := Config{Name: "q", VisibilityTimeout: 30 * time.Second, MaxAttempts: 5, RetryFactor: 1, ApplyTimeout: 10 * time.Second, DeadLetter: "q/dead"}
	wrong := []Config{
		{Name: "q", VisibilityTimeout: 20 * time.Second, MaxAttempts: 5, RetryFactor: 1, DeadLetter: "q/dead"},
		{Name: "q", VisibilityTimeout: 30 * time.Second, MaxAttempts: 4, RetryFactor: 1, DeadLetter: "q/dead"},
		{Name: "q", VisibilityTimeout: 30 * time.Second, MaxAttempts: 5, RetryFactor: 2, DeadLetter: "q/dead"},
		{Name: "q", VisibilityTimeout: 30 * time.Second, MaxAttempts: 5, RetryFactor: 1, DeadLetter: "q.dead"},
	}
	for _, runs := range append(wrong, right) {
		h, r := kernelUnder(t, Config{})
		q, err := h.group.Open(Config{Name: "q"})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		q.cfg = runs
		h.kernel.watch(Config{Name: "q"}, q)
		if runs == right {
			r.quiet(t)
			continue
		}
		r.saw(t, `queue "q" runs with `+fmt.Sprintf("%+v", runs))
	}
}

// A retry factor of zero is documented as a fixed interval.
func TestTheKernelReadsARetryFactorOfZeroAsOne(t *testing.T) {
	if got := retryWait(Config{RetryInterval: time.Minute}, 3); got != float64(time.Minute) {
		t.Fatalf("retryWait: got %v after attempt 3, want a minute", time.Duration(got))
	}
	h, r := kernelUnder(t, Config{RetryInterval: time.Minute})
	h.mustPush(t, "job", "one")
	h.mustNack(t)
	h.clock.advance(time.Minute)
	h.mustNack(t)
	h.clock.advance(time.Minute)
	h.mustClaim(t)
	r.quiet(t)
}

func TestTheKernelRefusesAnItemLeavingAQueueNobodyOpened(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	key := "queue/other/ready/" + stampAt(h.clock.now()) + "/job"
	h.write(t,
		set(key, encoded(t, record{ID: "job", Data: []byte("x"), DeliverAt: h.clock.now().UnixNano()})),
		set("queue/other/index/job", []byte(key)),
		set("queue/other/held", []byte("1")))
	r.saw(t, `{other job} arrived with no push`)

	r.said = ""
	h.write(t, del(key), del("queue/other/index/job"), del("queue/other/held"))
	r.saw(t, `{other job} left queue "other", which nobody opened`)
}

func TestTheKernelRefusesAClaimBeforeTheItemIsDue(t *testing.T) {
	h, r := kernelUnder(t, Config{Delay: time.Minute})
	h.mustPush(t, "job", "one")
	now := h.clock.now()
	h.kernel.beforeClaim(h.declared)
	deadline := now.Add(DefaultVisibilityTimeout)
	h.place(t, claimedKey(deadline), record{ID: "job", Data: []byte("one"), Attempts: 1, Deadline: deadline.UnixNano(), Token: "t"}, 3, readyKey(now.Add(time.Minute)))
	r.saw(t, `{build job} was claimed at `+strconv.FormatInt(now.UnixNano(), 10)+`, before it was due`)
}

// badClaim is one claim a broken Claim would write, and what the kernel says of it.
type badClaim struct {
	name     string
	data     string
	attempts uint32
	deadline time.Duration
	want     string
}

func TestTheKernelRefusesAClaimWrittenWrong(t *testing.T) {
	for _, bad := range []badClaim{
		{"attempts jump", "one", 2, DefaultVisibilityTimeout, `{build job} was claimed from attempt 0 to 2`},
		{"deadline past", "one", 1, 0, `which is past`},
		{"deadline off", "one", 1, time.Hour, `not the visibility timeout 30s after its claim`},
		{"payload changed", "two", 1, DefaultVisibilityTimeout, `{build job} was claimed with a payload or a time to be remembered it was not pushed with`},
	} {
		t.Run(bad.name, func(t *testing.T) {
			h, r := kernelUnder(t, Config{})
			h.mustPush(t, "job", "one")
			now := h.clock.now()
			h.kernel.beforeClaim(h.declared)
			deadline := now.Add(bad.deadline)
			h.place(t, claimedKey(deadline), record{ID: "job", Data: []byte(bad.data), Attempts: bad.attempts, Deadline: deadline.UnixNano(), Token: "t"}, 3, readyKey(now))
			r.saw(t, bad.want)
		})
	}
}

func TestTheKernelRefusesATokenHandedOutTwice(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	if err := h.Nack(d); err != nil {
		t.Fatalf("Nack: %v", err)
	}
	r.quiet(t)

	now := h.clock.now()
	h.kernel.beforeClaim(h.declared)
	deadline := now.Add(DefaultVisibilityTimeout)
	h.place(t, claimedKey(deadline), record{ID: "job", Data: []byte("one"), Attempts: 2, Deadline: deadline.UnixNano(), Token: d.Token}, 3, readyKey(now))
	r.saw(t, `under token "`+d.Token+`", which was handed out before`)
}

func TestTheKernelRefusesAClaimMovedWithoutComingBack(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	later := d.Deadline.Add(time.Minute)
	h.place(t, claimedKey(later), record{ID: "job", Data: []byte("one"), Attempts: 1, Deadline: later.UnixNano(), Token: d.Token}, 3, claimedKey(d.Deadline))
	r.saw(t, `{build job} moved from "`+claimedKey(d.Deadline)+`" to "`+claimedKey(later)+`", which nothing does`)
}

func TestTheKernelRefusesAnItemChangedOnItsWayBack(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	now := h.clock.now()
	h.kernel.beforeSettle(h.declared, d, failed)
	h.place(t, readyKey(now), record{ID: "job", Data: []byte("two"), Attempts: 1, DeliverAt: now.UnixNano()}, 3, claimedKey(d.Deadline))
	r.saw(t, `{build job} came back changed`)
}

func TestTheKernelRefusesAnItemBackBeforeItsRetryDelay(t *testing.T) {
	h, r := kernelUnder(t, Config{VisibilityTimeout: time.Second})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	h.clock.advance(time.Hour)
	now := h.clock.now()
	h.kernel.beforeSweep(h.declared)
	h.place(t, readyKey(now), record{ID: "job", Data: []byte("one"), Attempts: 1, DeliverAt: now.UnixNano()}, 3, claimedKey(d.Deadline))
	r.saw(t, `{build job} came back ready at `+strconv.FormatInt(now.UnixNano(), 10)+`, not 0s after its claim until`)

	h, r = kernelUnder(t, Config{RetryInterval: time.Minute, RetryFactor: 2})
	h.mustPush(t, "job", "one")
	d = h.mustClaim(t)
	now = h.clock.now()
	h.kernel.beforeSettle(h.declared, d, failed)
	h.place(t, readyKey(now), record{ID: "job", Data: []byte("one"), Attempts: 1, DeliverAt: now.UnixNano()}, 3, claimedKey(d.Deadline))
	r.saw(t, `{build job} came back ready at `+strconv.FormatInt(now.UnixNano(), 10)+`, not 1m0s after its claim until`)
}

func TestTheKernelTakesAnItemBackAtItsRetryDelay(t *testing.T) {
	h, r := kernelUnder(t, Config{VisibilityTimeout: time.Second, RetryInterval: time.Minute, RetryFactor: 2, RetryCeiling: 90 * time.Second})
	h.mustPush(t, "job", "one")
	h.mustNack(t)
	h.clock.advance(time.Minute)
	h.mustNack(t)
	h.clock.advance(90 * time.Second)
	d := h.mustClaim(t)
	h.clock.advance(time.Hour)
	h.kernel.beforeSweep(h.declared)
	back := d.Deadline.Add(90 * time.Second)
	h.place(t, readyKey(back), record{ID: "job", Data: []byte("one"), Attempts: 3, DeliverAt: back.UnixNano()}, 3, claimedKey(d.Deadline))
	r.quiet(t)
}

func TestTheKernelRefusesABurialReadyAtAnotherTime(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxAttempts: 1, VisibilityTimeout: time.Second})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	h.clock.advance(time.Hour)
	h.kernel.beforeSweep(h.declared)
	dead := "queue/build%2Fdead/ready/" + stampAt(d.Deadline) + "/job"
	h.write(t,
		del(claimedKey(d.Deadline)),
		del("queue/build/index/job"),
		set("queue/build/held", []byte("0")),
		set(dead, encoded(t, record{ID: "job", Data: []byte("one"), DeliverAt: d.Deadline.UnixNano()})),
		set("queue/build%2Fdead/index/job", []byte(dead)),
		set("queue/build%2Fdead/held", []byte("3")))
	r.saw(t, `{build/dead job} fell into the dead letter ready at `+strconv.FormatInt(d.Deadline.UnixNano(), 10)+`, not at its burial`)
}

func TestTheKernelRefusesAnExpireThatDropsWhatFits(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	pushed := map[string]time.Time{}
	for _, id := range []string{"a", "b", "c"} {
		pushed[id] = h.clock.now()
		h.mustPush(t, id, "1")
		h.clock.advance(time.Second)
	}
	drop := func(id string, held int) {
		t.Helper()
		h.write(t,
			del("queue/build/ready/"+stampAt(pushed[id])+"/"+id),
			del("queue/build/index/"+id),
			set("queue/build/held", []byte(strconv.Itoa(held))))
	}

	h.kernel.beforeExpire(h.declared, 0, 2)
	drop("a", 2)
	r.quiet(t)
	drop("b", 1)
	r.saw(t, `{build b} left ready within the budget of every Expire on "build" in flight`)

	// A second Expire beside the first: neither read the state before the write
	// alone, so the size budget is not judged.
	r.said = ""
	h.kernel.beforeExpire(h.declared, 0, 1)
	drop("c", 0)
	r.quiet(t)
}

func TestTheKernelRefusesAnExpireThatDropsTheNewest(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "big")
	h.kernel.beforeExpire(h.declared, 0, 1)
	h.write(t, del(readyKey(h.clock.now())), del("queue/build/index/job"), set("queue/build/held", []byte("0")))
	r.saw(t, `{build job} left ready within the budget of every Expire on "build" in flight`)
}

// An answer is judged against the store: each of these is a queue saying something
// the writes it made do not bear out.

func TestTheKernelRefusesADeliveryNoWriteClaimed(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	c := h.kernel.beforeClaim(h.declared)
	h.kernel.afterClaim(c, Delivery{ID: "job", Data: []byte("one"), Attempt: 1, Token: "forged"}, nil)
	r.saw(t, `under token "forged", which no write claimed`)

	r.said = ""
	d := h.mustClaim(t)
	c = h.kernel.beforeClaim(h.declared)
	h.kernel.afterClaim(c, d, nil)
	r.saw(t, `answered token "`+d.Token+`" twice`)
}

func TestTheKernelRefusesADeliveryOtherThanTheClaimWritten(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	now := h.clock.now()
	c := h.kernel.beforeClaim(h.declared)
	deadline := now.Add(DefaultVisibilityTimeout)
	h.place(t, claimedKey(deadline), record{ID: "job", Data: []byte("one"), Attempts: 1, Deadline: deadline.UnixNano(), Token: "t"}, 3, readyKey(now))
	r.quiet(t)
	h.kernel.afterClaim(c, Delivery{ID: "job", Data: []byte("one"), Attempt: 2, Deadline: deadline, Token: "t"}, nil)
	r.saw(t, `Claim on "build" answered "job" attempt 2 until `+strconv.FormatInt(deadline.UnixNano(), 10)+`, and the store claimed {build job} attempt 1`)
}

func TestTheKernelRefusesASettlementThatEndedNothing(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	c := h.kernel.beforeSettle(h.declared, d, acked)
	h.kernel.afterSettle(c, d, acked, nil)
	r.saw(t, `settling "job"'s claim "`+d.Token+`" on "build" succeeded, and the claim did not end by it`)
}

func TestTheKernelRefusesAPushThatHoldsNothing(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	c := h.kernel.beforePush(h.declared, []Item{{ID: "job", Data: []byte("one")}})
	h.kernel.afterPush(c, nil)
	r.saw(t, `Push of {build job} succeeded, and the queue neither held it nor took it`)
}

func TestTheKernelRefusesAQueueThatHidesWhatIsDue(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	c := h.kernel.beforeClaim(h.declared)
	h.kernel.afterClaim(c, Delivery{}, ErrNoItem)
	r.saw(t, `Claim on "build" answered that nothing is due, and {build job} has been due`)
}

func TestTheKernelRefusesASweepThatLeftAnExpiredClaim(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	h.mustClaim(t)
	h.clock.advance(time.Hour)
	c := h.kernel.beforeSweep(h.declared)
	h.kernel.afterSweep(c, nil)
	r.saw(t, `Sweep of "build" succeeded, and {build job} is still claimed past its deadline`)
}

func TestTheKernelRefusesARemoveThatLeftTheItem(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	c := h.kernel.beforeRemove(h.declared, "job")
	h.kernel.afterRemove(c, "job", nil)
	r.saw(t, `Remove of {build job} succeeded, and the item did not leave`)
}

func TestTheKernelRefusesAPassThatMiscounts(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	c := h.kernel.beforeExpire(h.declared, time.Second, 0)
	h.kernel.afterExpire(c, time.Second, 0, 1, nil)
	r.saw(t, `Expire on "build" answered 1 dropped, and 0 left`)

	r.said = ""
	p := h.kernel.beforeRetire(h.declared, time.Second)
	h.kernel.afterRetire(p, time.Second, 1, nil)
	r.saw(t, `Retire on "build" answered 1 moved, and 0 moved`)
}

// byHand claims id, ready at at, as a Claim would under token, and answers it.
func (h *harness) byHand(t *testing.T, id, data string, at time.Time, token string) Delivery {
	t.Helper()
	c := h.kernel.beforeClaim(h.declared)
	deadline := h.clock.now().Add(DefaultVisibilityTimeout)
	claimed := "queue/build/claimed/" + stampAt(deadline) + "/" + id
	h.write(t,
		del("queue/build/ready/"+stampAt(at)+"/"+id),
		set(claimed, encoded(t, record{ID: id, Data: []byte(data), Attempts: 1, Deadline: deadline.UnixNano(), Token: token})),
		set("queue/build/index/"+id, []byte(claimed)))
	d := Delivery{ID: id, Data: []byte(data), Attempt: 1, Deadline: deadline, Token: token, Horizon: horizon(h.Config(), 1, deadline)}
	h.kernel.afterClaim(c, d, nil)
	return d
}

func TestTheKernelRefusesAClaimOfAnythingButTheLongestDue(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	first := h.clock.now()
	h.mustPush(t, "old", "one")
	h.clock.advance(time.Second)
	h.mustPush(t, "new", "two")
	h.byHand(t, "new", "two", h.clock.now(), "t")
	r.saw(t, `{build new} was claimed while {build old} had been due longer, since `+strconv.FormatInt(first.UnixNano(), 10))
}

// A token is unique only among one item's deliveries, and items due at one time go
// in any order.
func TestTheKernelLetsTwoItemsShareAToken(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	now := h.clock.now()
	h.mustPush(t, "a", "one")
	h.mustPush(t, "b", "two")
	for _, d := range []Delivery{h.byHand(t, "b", "two", now, "t"), h.byHand(t, "a", "one", now, "t")} {
		if err := h.Ack(d); err != nil {
			t.Fatalf("Ack(%q): %v", d.ID, err)
		}
	}
	r.quiet(t)
}

// A push into a dead letter can meet a burial of its id: the push holds nothing new,
// and succeeds.
func TestTheKernelLetsAPushMeetABurialOfItsID(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxAttempts: 1, VisibilityTimeout: time.Second})
	dead := h.deadLetter(t)
	h.mustPush(t, "job", "one")
	h.mustClaim(t)
	h.clock.advance(time.Hour)
	items := []Item{{ID: "job", Data: []byte("two")}}
	c := h.kernel.beforePush(dead.declared, items)
	if err := h.Sweep(); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	err := dead.Queue.PushWith(items)
	h.kernel.afterPush(c, err)
	if err != nil {
		t.Fatalf("PushWith: %v", err)
	}
	r.quiet(t)
}

// A burial is no push though a push of its payload be in flight: it is ready from
// its burial, not after the dead letter's delay, and may pass its bound.
func TestTheKernelTellsABurialFromAPushOfItsPayload(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxAttempts: 1, VisibilityTimeout: time.Second})
	dead := h.open(t, Config{Name: "build/dead", Delay: time.Minute, MaxBytes: 1})
	h.mustPush(t, "job", "one")
	h.mustClaim(t)
	h.clock.advance(time.Hour)
	items := []Item{{ID: "job", Data: []byte("one")}}
	c := h.kernel.beforePush(dead.declared, items)
	if err := h.Sweep(); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	err := dead.Queue.PushWith(items)
	h.kernel.afterPush(c, err)
	if err != nil {
		t.Fatalf("PushWith: %v", err)
	}
	r.quiet(t)
}

// An Ack and a Nack of one delivery may run together. When the Nack buries the item
// the Ack finds nothing, and the claim ended by the Nack.
func TestTheKernelLetsANackBuryWhatAnAckWasAfter(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxAttempts: 1})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	c := h.kernel.beforeSettle(h.declared, d, acked)
	if err := h.Nack(d); err != nil {
		t.Fatalf("Nack: %v", err)
	}
	err := h.Queue.Ack(d)
	h.kernel.afterSettle(c, d, acked, err)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Ack: got %v, want ErrNotFound", err)
	}
	r.quiet(t)
}

// One name opened twice with two configs: each value's writes keep its own.
func TestTheKernelHoldsEachValueOfANameToItsOwnConfig(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxAttempts: 3})
	once := h.open(t, Config{Name: "build", MaxAttempts: 1})
	h.mustPush(t, "job", "one")
	h.mustNack(t)
	r.quiet(t)

	d, err := once.Claim()
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if err := once.Nack(d); err != nil {
		t.Fatalf("Nack: %v", err)
	}
	if ready, claimed := depthOf(t, h); ready+claimed != 0 {
		t.Fatalf("the queue holds %d ready and %d claimed, want the item buried", ready, claimed)
	}
	r.quiet(t)
}

// A refused call answers nothing, so the kernel holds it to nothing.
func TestTheKernelHoldsAFailedCallToNothing(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	c := h.kernel.beforePush(h.declared, []Item{{ID: "job", Data: []byte("one")}})
	h.kernel.afterPush(c, errors.New("the entry did not commit"))
	r.quiet(t)
}

func doneKey(at time.Time) string { return "queue/build/done/" + stampAt(at) + "/job" }

func TestTheKernelRefusesAnIdRememberedWithNoAck(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.write(t, set(doneKey(until), []byte("job")), set("queue/build/index/job", []byte(doneKey(until))))
	r.saw(t, `{build job} was remembered at "`+doneKey(until)+`" with no ack of it in flight`)
}

func TestTheKernelRefusesAnIdForgottenBeforeItsTime(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.handedOnAndAcked(t, "job", until)
	r.quiet(t)

	h.write(t, del(doneKey(until)), del("queue/build/index/job"))
	r.saw(t, `{build job} was forgotten by`)
}

func TestTheKernelRefusesAnIdForgottenWithNothingToForgetIt(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.handedOnAndAcked(t, "job", until)
	h.clock.advance(time.Minute)
	r.quiet(t)

	h.write(t, del(doneKey(until)), del("queue/build/index/job"))
	r.saw(t, `{build job} was forgotten with no Sweep of "build" in flight and no push of it`)
}

func TestTheKernelRefusesAnAckThatForgetsAtOnce(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.pushHandedOn(t, "job", "one", h.clock.now().Add(time.Minute))
	d := h.mustClaim(t)
	h.kernel.beforeSettle(h.declared, d, acked)
	h.write(t,
		del("queue/build/claimed/"+stampAt(d.Deadline)+"/job"),
		del("queue/build/index/job"),
		set("queue/build/held", []byte("0")))
	r.saw(t, `{build job} was acked and forgotten at once`)
}

func TestTheKernelRefusesAHorizonARedeliveryOutlasts(t *testing.T) {
	h, r := kernelUnder(t, Config{MaxAttempts: 3})
	h.mustPush(t, "job", "one")
	c := h.kernel.beforeClaim(h.declared)
	d, err := h.Queue.Claim()
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	d.Horizon = d.Deadline
	h.kernel.afterClaim(c, d, nil)
	r.saw(t, `with the horizon`)
}
