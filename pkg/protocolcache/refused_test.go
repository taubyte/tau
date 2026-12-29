package protocolcache

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Traces written by hand, each one step away from what the contract allows: the
// model must refuse every one, and allow the step done right.

var hourly = map[int]CacheLimits{1: watchedOnly}

var epoch = time.Unix(1_700_000_000, 0)

func watchedRead(call int, value string) []event {
	return []event{
		{kind: calling, cache: 1, call: call, read: "k"},
		{kind: asking, cache: 1, call: call, read: "k", session: "s", entry: uint64(call)},
		{kind: answered, cache: 1, call: call, read: "k", session: "s", entry: uint64(call), bound: true, value: value},
		{kind: returned, cache: 1, call: call, read: "k", value: value},
	}
}

func unwatchedRead(call int, value string) []event {
	return []event{
		{kind: calling, cache: 1, call: call, read: "k"},
		{kind: asking, cache: 1, call: call, read: "k"},
		{kind: answered, cache: 1, call: call, read: "k", value: value},
		{kind: returned, cache: 1, call: call, read: "k", value: value},
	}
}

func hit(call int, value string) []event {
	return []event{
		{kind: calling, cache: 1, call: call, read: "k"},
		{kind: returned, cache: 1, call: call, read: "k", value: value},
	}
}

var (
	readied   = []event{{kind: ready, session: "s"}}
	counts    = []event{{kind: counted, session: "s"}}
	goingLive = append(readied[:1:1], counts...)
	tells     = []event{{kind: notified, cache: 1}}
)

// traceOf is parts one after the other, at one moment.
func traceOf(parts ...[]event) []event {
	var out []event
	for _, p := range parts {
		for _, e := range p {
			if e.at.IsZero() {
				e.at = epoch
			}
			out = append(out, e)
		}
	}
	return out
}

func refusedFor(t *testing.T, events []event, why string) {
	t.Helper()
	refusedUnder(t, events, hourly, why)
}

func refusedUnder(t *testing.T, events []event, limits map[int]CacheLimits, why string) {
	t.Helper()
	found := breaches(events, limits)
	require.NotEmpty(t, found, "the model allowed it")
	for _, f := range found {
		if strings.Contains(f.what, why) {
			return
		}
	}
	t.Fatalf("refused, but not for %q: %v", why, found)
}

func TestTheModelRefusesAnAnswerHandedOutAfterItsSessionNamedIt(t *testing.T) {
	named := []event{{kind: named, session: "s", entries: []uint64{1}}, tells[0], {kind: toldAll, session: "s"}}
	refusedFor(t, traceOf(goingLive, watchedRead(1, "v1"), named, hit(2, "v1")), "kept at no moment")
	require.Empty(t, breaches(traceOf(goingLive, watchedRead(1, "v1"), hit(2, "v1"), named, watchedRead(3, "v2")), hourly))

	ended := []event{{kind: ended, session: "s"}, tells[0], {kind: closed, session: "s"}}
	refusedFor(t, traceOf(goingLive, watchedRead(1, "v1"), ended, hit(2, "v1")), "kept at no moment")
}

func TestTheModelRefusesAnUnwatchedAnswerHandedOutOnceASessionWentLive(t *testing.T) {
	refusedFor(t, traceOf(unwatchedRead(1, "v1"), readied, tells, counts, hit(2, "v1")), "kept at no moment")
	require.Empty(t, breaches(traceOf(unwatchedRead(1, "v1"), hit(2, "v1")), hourly))
}

// An answer none watches is cached only until a session goes live: the first to go
// live tells the reader and lets it go, and one after has nothing left to tell of.
func TestTheModelAsksATellOnlyOfTheSessionThatPassedAnAnswer(t *testing.T) {
	second := []event{{kind: ready, session: "t"}, {kind: counted, session: "t"}}
	read := unwatchedRead(1, "v1")
	require.Empty(t, breaches(traceOf(read, readied, tells, counts, second), hourly))
	refusedFor(t, traceOf(read, second, readied, tells, counts), "the reader was not told")
	refusedFor(t, traceOf(read, readied, tells, counts, second, hit(2, "v1")), "kept at no moment")

	// One asked as a session went live may have been passed by it, its Get telling the
	// reader as it lets it go, or kept until the next tells.
	require.Empty(t, breaches(traceOf(read[:1], readied, read[1:2], counts, read[2:3], tells, read[3:], second), hourly))
	require.Empty(t, breaches(traceOf(read[:1], readied, read[1:2], counts, read[2:], second[:1], tells, second[1:]), hourly))
	refusedFor(t, traceOf(read[:1], readied, read[1:2], counts, read[2:], second), "the reader was not told")
}

func TestTheModelRefusesAnAnswerFoundBeingReadOnceForgottenOrChanged(t *testing.T) {
	read := watchedRead(1, "v1")
	joins := []event{{kind: calling, cache: 1, call: 2, read: "k"}}
	joined := []event{{kind: returned, cache: 1, call: 2, read: "k", value: "v1"}}
	forgets := []event{{kind: forgetting, cache: 1, read: "k"}, {kind: forgot, cache: 1, read: "k"}}
	require.Empty(t, breaches(traceOf(goingLive, read[:2], joins, forgets, read[2:], joined), hourly))
	refusedFor(t, traceOf(goingLive, read[:2], forgets, joins, read[2:], joined), "kept at no moment")

	named := []event{{kind: named, session: "s", entries: []uint64{1}}, tells[0], {kind: toldAll, session: "s"}}
	refusedFor(t, traceOf(goingLive, read[:2], joins, named, read[2:], joined), "kept at no moment")
}

func TestTheModelRefusesAWatchedAnswerAskedAgain(t *testing.T) {
	refusedFor(t, traceOf(goingLive, watchedRead(1, "v1"), watchedRead(2, "v1")), "asked k again")

	// Unless it may have gone: past its budget, or forgotten.
	later := watchedRead(2, "v1")
	for i := range later {
		later[i].at = epoch.Add(2 * time.Hour)
	}
	require.Empty(t, breaches(traceOf(goingLive, watchedRead(1, "v1"), later), hourly))
	forgets := []event{{kind: forgetting, cache: 1, read: "k"}, {kind: forgot, cache: 1, read: "k"}}
	require.Empty(t, breaches(traceOf(goingLive, watchedRead(1, "v1"), forgets, watchedRead(2, "v1")), hourly))
}

func TestTheModelRefusesAReaderLeftUntold(t *testing.T) {
	named := []event{{kind: named, session: "s", entries: []uint64{1}}, {kind: toldAll, session: "s"}}
	refusedFor(t, traceOf(goingLive, watchedRead(1, "v1"), named), "the reader was not told")

	closing := []event{{kind: ended, session: "s"}, {kind: closed, session: "s"}}
	refusedFor(t, traceOf(goingLive, watchedRead(1, "v1"), closing), "the reader was not told")

	refusedFor(t, traceOf(unwatchedRead(1, "v1"), goingLive), "the reader was not told")
	require.Empty(t, breaches(traceOf(unwatchedRead(1, "v1"), readied, tells, counts), hourly))

	// A Get that found a read coming back with no answer reads again uncached, and
	// nothing it read is cached for a session to pass by.
	failed := []event{
		{kind: calling, cache: 1, call: 1, read: "k"},
		{kind: asking, cache: 1, call: 1, read: "k"},
		{kind: calling, cache: 1, call: 2, read: "k"},
		{kind: answered, cache: 1, call: 1, read: "k", err: errDown.Error()},
		{kind: returned, cache: 1, call: 1, read: "k", err: errDown.Error()},
	}
	require.Empty(t, breaches(traceOf(failed, unwatchedRead(2, "v1")[1:], goingLive), hourly))

	// Nor is one read again by a Get that found a read whose session did not bind it.
	unbinding := watchedRead(1, "v1")
	unbinding[2].bound = false
	joins := []event{{kind: calling, cache: 1, call: 2, read: "k"}}
	later := []event{{kind: ready, session: "t"}, {kind: counted, session: "t"}}
	require.Empty(t, breaches(traceOf(goingLive, unbinding[:2], joins, unbinding[2:], unwatchedRead(2, "v1")[1:], later), hourly))

	// Nor one read again by a Get that found a read a session may have passed as it
	// came back, which the cache may not have kept.
	passing, again := unwatchedRead(1, "v1"), unwatchedRead(2, "v1")
	require.Empty(t, breaches(traceOf(passing[:2], again[:1], readied, passing[2:3], tells, counts, passing[3:], again[1:], later), hourly))

	// Nor is an answer forgotten before it landed, nor one read on a session that did
	// not bind it, which is never cached.
	read := unwatchedRead(1, "v1")
	forgets := []event{{kind: forgetting, cache: 1, read: "k"}, {kind: forgot, cache: 1, read: "k"}}
	require.Empty(t, breaches(traceOf(read[:2], goingLive, forgets, read[2:]), hourly))

	unbound := watchedRead(1, "v1")
	unbound[2].bound = false
	heard := []event{{kind: heard, session: "s"}}
	ends := []event{{kind: ended, session: "s"}, {kind: closed, session: "s"}}
	other := []event{{kind: ready, session: "t"}, {kind: counted, session: "t"}}
	require.Empty(t, breaches(traceOf(goingLive, unbound[:2], ends[:1], unbound[2:], ends[1:], other), hourly))
	require.Empty(t, breaches(traceOf(goingLive, unbound, heard, ends, other), hourly))
}

// An answer read on a live session that its node did not bind is watched by nobody,
// so it is not cached: only one read with no session is, and only briefly.
func TestTheModelRefusesAnAnswerItsSessionDidNotBindHandedOut(t *testing.T) {
	unbound := watchedRead(1, "v1")
	unbound[2].bound = false
	refusedFor(t, traceOf(goingLive, unbound, hit(2, "v1")), "kept at no moment")
	require.Empty(t, breaches(traceOf(goingLive, unbound, watchedRead(2, "v1")), hourly), "asked again, as it must be")
	require.Empty(t, breaches(traceOf(unwatchedRead(1, "v1"), hit(2, "v1")), hourly), "with no session it is cached")
}

// Max counts the answers the cache keeps: one forgotten or changed is no longer one
// of them, and makes no room by letting another go.
func TestTheModelRefusesAnAnswerLetGoWithinMax(t *testing.T) {
	two := map[int]CacheLimits{1: {Max: 2, Watched: time.Hour, Unwatched: time.Hour}}
	read := func(call int, key string) []event {
		out := watchedRead(call, "v")
		for i := range out {
			out[i].read = key
		}
		return out
	}
	forgets := []event{{kind: forgetting, cache: 1, read: "x"}, {kind: forgot, cache: 1, read: "x"}}
	named := []event{{kind: named, session: "s", entries: []uint64{2}}, tells[0], {kind: toldAll, session: "s"}}

	for name, gone := range map[string][]event{"forgotten": forgets, "changed": named} {
		t.Run(name, func(t *testing.T) {
			refusedUnder(t, traceOf(goingLive, read(1, "y"), read(2, "x"), gone, read(3, "z"), read(4, "y")), two, "asked y again")
		})
	}
	// Three kept, the oldest may go.
	require.Empty(t, breaches(traceOf(goingLive, read(1, "y"), read(2, "x"), read(3, "z"), read(4, "y")), two))
}

func TestTheModelRefusesAGetHandingBackWhatItWasNotAnswered(t *testing.T) {
	asked := unwatchedRead(1, "v1")
	asked[3].value = "v2"
	refusedFor(t, traceOf(asked), "not its own answer")
	twice := append(unwatchedRead(1, "v1")[:3], unwatchedRead(1, "v1")[1:]...)
	refusedFor(t, traceOf(twice), "asked 2 times")
}
