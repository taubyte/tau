package protocolcache

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A trace is what a reader's cache did, recorded through the interfaces it is built
// on and nothing inside it: the reads it asked a node (Read.From), its sessions'
// streams (Node.Watch, Stream), the nodes it let go (Node.Close), what it told its
// reader (Changed), and what each Get handed back. model_test.go checks a trace
// against the contract.

type kind uint8

const (
	// calling and returned bound a Get.
	calling kind = iota
	returned
	// asking and answered bound a read asked of a node.
	asking
	answered
	// ready is a session's first event, naming it.
	ready
	// counted is the session's second receive: by then it is live and counted.
	counted
	// named is a session naming entries that changed.
	named
	// toldAll is the receive after a naming: every entry it named was told by then.
	toldAll
	// heard is any other event of a session.
	heard
	// ended is a session's stream ending.
	ended
	// closed is a session's node let go, after everything bound there was.
	closed
	// notified is the reader told.
	notified
	// forgetting and forgot bound a Forget.
	forgetting
	forgot
)

var kindNames = [...]string{"calling", "returned", "asking", "answered", "ready", "counted", "named",
	"toldAll", "heard", "ended", "closed", "notified", "forgetting", "forgot"}

func (k kind) String() string { return kindNames[k] }

type event struct {
	kind    kind
	cache   int
	call    int
	read    string
	session string
	entry   uint64
	entries []uint64
	bound   bool
	value   string
	err     string
	// at is the cache's clock when the event was recorded.
	at time.Time
}

func (e event) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s", e.kind)
	if e.call != 0 {
		fmt.Fprintf(&b, " call=%d", e.call)
	}
	if e.read != "" {
		fmt.Fprintf(&b, " read=%s", e.read)
	}
	if e.session != "" {
		fmt.Fprintf(&b, " session=%.6s", e.session)
	}
	if e.entry != 0 {
		fmt.Fprintf(&b, " entry=%d", e.entry)
	}
	if len(e.entries) > 0 {
		fmt.Fprintf(&b, " entries=%v", e.entries)
	}
	switch e.kind {
	case answered:
		fmt.Fprintf(&b, " bound=%t", e.bound)
		fallthrough
	case returned:
		fmt.Fprintf(&b, " value=%q err=%q", e.value, e.err)
	}
	return b.String()
}

// clock is the time a cache stamps its answers with.
type clock interface {
	Now() time.Time
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// handClock is a time a test moves.
type handClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *handClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *handClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type trace struct {
	clock clock
	calls atomic.Int64
	// readied closes when the first session's Ready arrives.
	readied chan struct{}
	once    sync.Once

	mu     sync.Mutex
	events []event
	// limits are each traced cache's, by its id.
	limits map[int]CacheLimits
}

func newTrace(c clock) *trace { return &trace{clock: c, readied: make(chan struct{})} }

func (tr *trace) add(e event) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	e.at = tr.clock.Now()
	tr.events = append(tr.events, e)
}

func (tr *trace) snapshot() ([]event, map[int]CacheLimits) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	limits := map[int]CacheLimits{}
	for id, l := range tr.limits {
		limits[id] = l
	}
	return append([]event(nil), tr.events...), limits
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// callOf is which Get a read is asked for, carried on the context Get hands From.
type callOf struct{ cache, call int }

type callKey struct{}

func callFrom(ctx context.Context) callOf {
	c, _ := ctx.Value(callKey{}).(callOf)
	return c
}

// recordedStream is a session's stream, recorded as the watcher reads it. One
// goroutine at a time receives from it.
type recordedStream struct {
	Stream
	n        *node
	receives int
	naming   bool
	session  string
}

func (s *recordedStream) Receive() bool {
	tr := s.n.tr
	s.receives++
	if s.receives == 2 {
		tr.add(event{kind: counted, session: s.session})
	}
	if s.naming {
		s.naming = false
		tr.add(event{kind: toldAll, session: s.session})
	}
	if !s.Stream.Receive() {
		if s.session != "" {
			tr.add(event{kind: ended, session: s.session})
		}
		return false
	}
	m := s.Stream.Msg()
	switch {
	case m.GetReady() != nil:
		s.session = m.GetReady().GetSession()
		tr.mu.Lock()
		s.n.session = s.session
		tr.mu.Unlock()
		tr.add(event{kind: ready, session: s.session})
		tr.once.Do(func() { close(tr.readied) })
	case m.GetChanged() != nil:
		s.naming = true
		tr.add(event{kind: named, session: s.session, entries: m.GetChanged().GetEntries()})
	default:
		tr.add(event{kind: heard, session: s.session})
	}
	return true
}

// teller records the reader told, and tells whoever the test asked to be told.
type teller struct {
	tr    *trace
	cache int
	to    Changed
}

func (n teller) Changed() {
	n.tr.add(event{kind: notified, cache: n.cache})
	if n.to != nil {
		n.to.Changed()
	}
}

// keyed is a read a trace names by its key.
type keyed interface {
	Read[*node, string]
	traceKey() string
}

// tracedCache is a cache whose Gets and Forgets are recorded.
type tracedCache[R keyed] struct {
	*Cache[*node, R, string]
	tr *trace
	id int
}

var cacheIDs atomic.Int64

func traced[R keyed](tr *trace, w *Watcher[*node], limits CacheLimits) *tracedCache[R] {
	c := &tracedCache[R]{Cache: NewCache[*node, R, string](w, limits, absences{}), tr: tr, id: int(cacheIDs.Add(1))}
	c.now = tr.clock.Now
	tr.mu.Lock()
	if tr.limits == nil {
		tr.limits = map[int]CacheLimits{}
	}
	tr.limits[c.id] = limits
	tr.mu.Unlock()
	c.Cache.Tell(teller{tr: tr, cache: c.id})
	return c
}

func (c *tracedCache[R]) Get(ctx context.Context, r R) (string, error) {
	call := int(c.tr.calls.Add(1))
	c.tr.add(event{kind: calling, cache: c.id, call: call, read: r.traceKey()})
	v, err := c.Cache.Get(context.WithValue(ctx, callKey{}, callOf{cache: c.id, call: call}), r)
	c.tr.add(event{kind: returned, cache: c.id, call: call, read: r.traceKey(), value: v, err: errText(err)})
	return v, err
}

func (c *tracedCache[R]) Forget(r R) {
	c.tr.add(event{kind: forgetting, cache: c.id, read: r.traceKey()})
	c.Cache.Forget(r)
	c.tr.add(event{kind: forgot, cache: c.id, read: r.traceKey()})
}

// Tell keeps the trace told, as well as to.
func (c *tracedCache[R]) Tell(to Changed) { c.Cache.Tell(teller{tr: c.tr, cache: c.id, to: to}) }

func (r keyRead) traceKey() string  { return r.key }
func (r slowRead) traceKey() string { return r.key }
