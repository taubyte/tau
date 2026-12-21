package queue

import (
	"errors"
	"fmt"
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

// An answer is judged against the store: each of these is a queue saying something
// the writes it made do not bear out.

func TestTheKernelRefusesADeliveryNoWriteClaimed(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	c := h.kernel.beforeClaim("build")
	h.kernel.afterClaim(c, Delivery{ID: "job", Data: []byte("one"), Attempt: 1, Token: "forged"}, nil)
	r.saw(t, `under token "forged", which no write claimed`)

	r.said = ""
	d := h.mustClaim(t)
	c = h.kernel.beforeClaim("build")
	h.kernel.afterClaim(c, d, nil)
	r.saw(t, `answered token "`+d.Token+`" twice`)
}

func TestTheKernelRefusesASettlementThatEndedNothing(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	d := h.mustClaim(t)
	c := h.kernel.beforeSettle("build", d, acked)
	h.kernel.afterSettle(c, d, acked, nil)
	r.saw(t, `settling "job"'s claim "`+d.Token+`" on "build" succeeded, and the claim did not end by it`)
}

func TestTheKernelRefusesAPushThatHoldsNothing(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	c := h.kernel.beforePush("build", []Item{{ID: "job", Data: []byte("one")}})
	h.kernel.afterPush(c, nil)
	r.saw(t, `Push of {build job} succeeded, and the queue neither held it nor took it`)
}

func TestTheKernelRefusesAQueueThatHidesWhatIsDue(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	c := h.kernel.beforeClaim("build")
	h.kernel.afterClaim(c, Delivery{}, ErrNoItem)
	r.saw(t, `Claim on "build" answered that nothing is due, and {build job} has been due`)
}

func TestTheKernelRefusesASweepThatLeftAnExpiredClaim(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	h.mustClaim(t)
	h.clock.advance(time.Hour)
	c := h.kernel.beforeSweep("build")
	h.kernel.afterSweep(c, nil)
	r.saw(t, `Sweep of "build" succeeded, and {build job} is still claimed past its deadline`)
}

func TestTheKernelRefusesARemoveThatLeftTheItem(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	c := h.kernel.beforeRemove("build", "job")
	h.kernel.afterRemove(c, "job", nil)
	r.saw(t, `Remove of {build job} succeeded, and the item did not leave`)
}

func TestTheKernelRefusesAPassThatMiscounts(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.mustPush(t, "job", "one")
	c := h.kernel.beforeExpire("build", time.Second, 0)
	h.kernel.afterExpire(c, time.Second, 0, 1, nil)
	r.saw(t, `Expire on "build" answered 1 dropped, and 0 left`)

	r.said = ""
	p := h.kernel.beforeRetire("build", time.Second)
	h.kernel.afterRetire(p, time.Second, 1, nil)
	r.saw(t, `Retire on "build" answered 1 moved, and 0 moved`)
}

// A refused call answers nothing, so the kernel holds it to nothing.
func TestTheKernelHoldsAFailedCallToNothing(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	c := h.kernel.beforePush("build", []Item{{ID: "job", Data: []byte("one")}})
	h.kernel.afterPush(c, errors.New("the entry did not commit"))
	r.quiet(t)
}
