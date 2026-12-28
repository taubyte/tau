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
	found := breaches(events, hourly)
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

	// Nor is an answer forgotten before it landed, nor one read unbound on a session
	// that may have ended before its Get returned, which let it go as changed.
	read := unwatchedRead(1, "v1")
	forgets := []event{{kind: forgetting, cache: 1, read: "k"}, {kind: forgot, cache: 1, read: "k"}}
	require.Empty(t, breaches(traceOf(read[:2], goingLive, forgets, read[2:]), hourly))

	unbound := watchedRead(1, "v1")
	unbound[2].bound = false
	heard := []event{{kind: heard, session: "s"}}
	ends := []event{{kind: ended, session: "s"}, {kind: closed, session: "s"}}
	other := []event{{kind: ready, session: "t"}, {kind: counted, session: "t"}}
	require.Empty(t, breaches(traceOf(goingLive, unbound[:2], ends[:1], unbound[2:], ends[1:], other), hourly))
	refusedFor(t, traceOf(goingLive, unbound, heard, ends, other), "the reader was not told")
}

func TestTheModelRefusesAGetHandingBackWhatItWasNotAnswered(t *testing.T) {
	asked := unwatchedRead(1, "v1")
	asked[3].value = "v2"
	refusedFor(t, traceOf(asked), "not its own answer")
	twice := append(unwatchedRead(1, "v1")[:3], unwatchedRead(1, "v1")[1:]...)
	refusedFor(t, traceOf(twice), "asked 2 times")
}
