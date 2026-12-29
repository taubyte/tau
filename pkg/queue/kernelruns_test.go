package queue

import (
	"testing"
	"time"
)

// The kernel's rules for runs, each shown refusing a write that breaks it.

const run1 = "00000000000000000001"

func runKey(at time.Time, run string) string { return readyKey(at) + "/" + run }

// startedBy is a run of job started by a Start the kernel sees, with its window open
// until until.
func (h *harness) startedBy(t *testing.T, until time.Time) {
	t.Helper()
	if err := h.Start("job", []byte("one"), until); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

func TestTheKernelRefusesAnItemOfARunNoStartGave(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	at := h.clock.now()
	h.write(t,
		set(runKey(at, run1), encoded(t, record{ID: "job", Run: 1, DeliverAt: at.UnixNano()})),
		set("queue/build/index/job/"+run1, []byte(runKey(at, run1))))
	r.saw(t, `{build job run 1} is held, and no start was given its run`)
}

func TestTheKernelRefusesARunSpelledTwoWays(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	at := h.clock.now()
	h.write(t, set(runKey(at, "00000000000000000000"), encoded(t, record{ID: "job", DeliverAt: at.UnixNano()})))
	r.saw(t, `names no run`)
}

func TestTheKernelRefusesARecordOfAnotherRun(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.startedBy(t, time.Time{})
	r.quiet(t)
	at := h.clock.now()
	h.write(t, set(runKey(at, run1), encoded(t, record{ID: "job", Run: 2, DeliverAt: at.UnixNano()})))
	r.saw(t, `holds the record of "job" run 2`)
}

func TestTheKernelRefusesARunTheCounterDidNotGive(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	c := h.kernel.beforeStart(h.declared, "job", []byte("one"), time.Time{})
	at := h.clock.now()
	three := "00000000000000000003"
	h.write(t,
		set(runKey(at, three), encoded(t, record{ID: "job", Run: 3, Data: []byte("one"), DeliverAt: at.UnixNano()})),
		set("queue/build/index/job/"+three, []byte(runKey(at, three))),
		set("queue/build/held", []byte("3")),
		set(runsKey, []byte("3")))
	h.kernel.afterStart(c, nil)
	r.saw(t, `{build job run 3} was started as run 3, and the counter went from 0 to 3`)
}

func TestTheKernelRefusesACounterThatGoesBack(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.startedBy(t, time.Time{})
	if err := h.Ack(h.mustClaim(t)); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	r.quiet(t)
	h.write(t, del(runsKey))
	r.saw(t, `the run counter went back from 1 to 0`)
}

func TestTheKernelRefusesACounterThatGrowsWithNoRun(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.write(t, set(runsKey, []byte("1")))
	r.saw(t, `the run counter went from 0 to 1, and 0 items of run 1 arrived`)
}

func TestTheKernelRefusesAStartInsideItsWindow(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.startedBy(t, until)
	r.quiet(t)

	c := h.kernel.beforeStart(h.declared, "job", []byte("two"), until)
	at := h.clock.now()
	two := "00000000000000000002"
	h.write(t,
		set(runKey(at, two), encoded(t, record{ID: "job", Run: 2, Data: []byte("two"), DeliverAt: at.UnixNano()})),
		set("queue/build/index/job/"+two, []byte(runKey(at, two))),
		set("queue/build/held", []byte("6")),
		set(runsKey, []byte("2")))
	h.kernel.afterStart(c, nil)
	r.saw(t, `{build job run 2} was started inside the window of run 1`)
}

func TestTheKernelRefusesAStartThatLeavesNoWindow(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	c := h.kernel.beforeStart(h.declared, "job", []byte("one"), h.clock.now().Add(time.Minute))
	at := h.clock.now()
	h.write(t,
		set(runKey(at, run1), encoded(t, record{ID: "job", Run: 1, Data: []byte("one"), DeliverAt: at.UnixNano()})),
		set("queue/build/index/job/"+run1, []byte(runKey(at, run1))),
		set("queue/build/held", []byte("3")),
		set(runsKey, []byte("1")))
	h.kernel.afterStart(c, nil)
	r.saw(t, `{build job run 1} was started with no window for its run`)
}

func TestTheKernelRefusesAWindowNoStartOpened(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	until := h.clock.now().Add(time.Minute)
	c := h.kernel.beforeStart(h.declared, "job", []byte("one"), time.Time{})
	at := h.clock.now()
	window := "queue/build/started/" + stampAt(until) + "/job"
	h.write(t,
		set(runKey(at, run1), encoded(t, record{ID: "job", Run: 1, Data: []byte("one"), DeliverAt: at.UnixNano()})),
		set("queue/build/index/job/"+run1, []byte(runKey(at, run1))),
		set("queue/build/held", []byte("3")),
		set(runsKey, []byte("1")),
		set(window, []byte("1")),
		set("queue/build/start/job", []byte(window)))
	h.kernel.afterStart(c, nil)
	r.saw(t, `was given the window "`+window+`" with no Start of it until`)
}

func TestTheKernelRefusesAWindowWithNoPointer(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.write(t, set("queue/build/started/"+stampAt(h.clock.now())+"/job", []byte("1")))
	r.saw(t, `is a start held under`)
}

func TestTheKernelRefusesAWindowClosedBeforeItsTime(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.startedBy(t, until)
	r.quiet(t)

	h.write(t, del("queue/build/started/"+stampAt(until)+"/job"), del("queue/build/start/job"))
	r.saw(t, `had its window closed by`)
}

func TestTheKernelRefusesAWindowClosedWithNothingToCloseIt(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.startedBy(t, until)
	h.clock.advance(time.Minute)
	r.quiet(t)

	h.write(t, del("queue/build/started/"+stampAt(until)+"/job"), del("queue/build/start/job"))
	r.saw(t, `had its window closed with no Sweep of "build" or Start of it in flight`)
}

func TestTheKernelRefusesAStartThatDidNothing(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	c := h.kernel.beforeStart(h.declared, "job", []byte("one"), h.clock.now().Add(time.Minute))
	h.kernel.afterStart(c, nil)
	r.saw(t, `Start of {build job} succeeded, and the queue neither held a window for it nor started a run`)
}

func TestTheKernelRefusesASweepThatLeavesAClosedWindow(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	until := h.clock.now().Add(time.Minute)
	h.startedBy(t, until)
	h.clock.advance(time.Minute)
	r.quiet(t)

	c := h.kernel.beforeSweep(h.declared)
	h.kernel.afterSweep(c, nil)
	r.saw(t, `still holds its window past its time`)
}

func TestTheKernelPassesAStartThatFailed(t *testing.T) {
	h, r := kernelUnder(t, Config{})
	h.store.failBatches(errFault)
	if err := h.Start("job", []byte("one"), h.clock.now().Add(time.Minute)); err == nil {
		t.Fatal("a start whose entry was refused succeeded")
	}
	h.store.failBatches(nil)
	h.store.loseAnswers(errFault)
	if err := h.Start("job", []byte("one"), h.clock.now().Add(time.Minute)); err == nil {
		t.Fatal("a start whose answer was lost succeeded")
	}
	h.store.loseAnswers(nil)
	h.startedBy(t, h.clock.now().Add(time.Minute))
	r.quiet(t)
}
