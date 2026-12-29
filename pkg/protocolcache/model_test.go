package protocolcache

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

// The contract cache.go states, as what a reader may see: a state machine over one
// answer at a time.
//
//	reading  --answered, watched, or asked on no session---------> kept
//	reading  --answered, no answer, unbound on a session, lost,
//	           or passed unwatched---------------------------------> gone
//	reading  --its session names it or ends----------------------> reading, changed
//	reading  --Forget--------------------------------------------> reading, forgotten
//	reading  --a session goes live after it was asked------------> reading, passed
//	kept, watched    --its session names it or ends---------------> gone
//	kept, unwatched  --a session goes live after it was asked-----> gone
//	kept     --Forget---------------------------------------------> gone
//	kept     --more than Max kept when another is kept-----------> gone, the oldest
//	kept     --its budget passes, Watched or Unwatched------------> handed out no more
//
// An answer is watched when it was read on a session and the node bound it there. One
// read on a session that the node did not bind is watched by nobody, and only an
// answer asked on no session may be kept unwatched. Max counts the answers kept, not
// those already gone.
//
// Every step that makes an answer gone is one the reader cannot see happen: a trace
// records a moment before and a moment after it. The machine below takes each step
// at the latest moment it may have happened, so an answer handed out is checked
// against the most it could still have been kept; the checks on asking and telling
// take each at the earliest.
//
// What a reader may see:
//   - a Get that asks hands back what it was answered;
//   - one that does not ask hands back an answer kept at some moment while it ran, one
//     asked while it ran, or one it found being read and still unforgotten, which did
//     not change while it was read; never a failure to look;
//   - a watched answer is asked again only once it may have gone: named, its session
//     ended, its budget passed, forgotten, or let go when the cache may have kept more
//     than Max;
//   - the reader is told when a session names a watched answer the cache holds, when
//     a session holding one ends, and when a session goes live while the cache holds
//     an answer none watches.

type phase uint8

const (
	reading phase = iota
	kept
	gone
)

// reply is one answer as the model follows it.
type reply struct {
	cache   int
	read    string
	call    int
	session string
	entry   uint64
	// asked and back are the seqs of its asking and its answer; back is -1 while
	// it is read.
	asked, back int
	bound       bool
	ok          bool
	value, err  string
	phase       phase
	// changed: its session named it or ended while it was read.
	changed bool
	// forgotAt is the seq of the first Forget to let it go while it was read.
	forgotAt int
	// passed: a session went live after it was asked.
	passed bool
	// admitted: it was kept when it came back, and counts against Max.
	admitted bool
	goneAt   int
}

func (r *reply) watched() bool { return r.session != "" && r.bound }

type readOf struct {
	cache int
	read  string
}

type model struct {
	limits   map[int]CacheLimits
	replies  []*reply
	asks     map[int][]*reply
	reads    map[readOf][]*reply
	bindings map[string]map[uint64]*reply
	ready    map[string]int
	naming   map[string][]uint64
	// forgets are the Forgets of each read begun and not yet returned, by seq.
	forgets map[readOf][]int
}

func newModel(limits map[int]CacheLimits) *model {
	return &model{
		limits: limits, asks: map[int][]*reply{}, reads: map[readOf][]*reply{},
		bindings: map[string]map[uint64]*reply{}, ready: map[string]int{}, naming: map[string][]uint64{},
		forgets: map[readOf][]int{},
	}
}

// isAnswer is an error a reader may cache: an absence.
func isAnswer(err string) bool { return err == "" || err == errAbsent.Error() }

func (m *model) step(i int, e event) {
	switch e.kind {
	case asking:
		if e.cache == 0 {
			return
		}
		r := &reply{cache: e.cache, read: e.read, call: e.call, session: e.session, entry: e.entry,
			asked: i, back: -1, goneAt: math.MaxInt, forgotAt: math.MaxInt}
		m.replies = append(m.replies, r)
		m.asks[e.call] = append(m.asks[e.call], r)
		of := readOf{e.cache, e.read}
		m.reads[of] = append(m.reads[of], r)
		if e.session != "" {
			if m.bindings[e.session] == nil {
				m.bindings[e.session] = map[uint64]*reply{}
			}
			m.bindings[e.session][e.entry] = r
		}
	case answered:
		asks := m.asks[e.call]
		if e.cache == 0 || len(asks) == 0 {
			return
		}
		r := asks[len(asks)-1]
		r.back, r.bound, r.ok, r.value, r.err = i, e.bound, isAnswer(e.err), e.value, e.err
		unbound := r.session != "" && !r.bound
		if !r.ok || unbound || r.changed || r.forgotAt < math.MaxInt || (r.passed && !r.watched()) {
			m.drop(r, i)
			return
		}
		r.phase, r.admitted = kept, true
	case ready:
		m.ready[e.session] = i
	case counted:
		since := m.ready[e.session]
		for _, r := range m.replies {
			if r.asked < since {
				m.pass(r, i)
			}
		}
	case named:
		m.naming[e.session] = append(m.naming[e.session], e.entries...)
	case toldAll:
		for _, entry := range m.naming[e.session] {
			if r := m.bindings[e.session][entry]; r != nil {
				m.end(r, i)
			}
		}
		delete(m.naming, e.session)
	case closed:
		for _, r := range m.bindings[e.session] {
			m.end(r, i)
		}
	case forgetting:
		of := readOf{e.cache, e.read}
		m.forgets[of] = append(m.forgets[of], i)
	case forgot:
		// Which Forget returned is not recorded: the one begun first is the one that
		// lets the fewest answers go.
		of := readOf{e.cache, e.read}
		if len(m.forgets[of]) == 0 {
			return
		}
		since := m.forgets[of][0]
		m.forgets[of] = m.forgets[of][1:]
		for _, r := range m.reads[of] {
			if r.asked < since {
				m.forget(r, i)
			}
		}
	}
}

// end is r's session naming it, or ending.
func (m *model) end(r *reply, i int) {
	switch {
	case r.phase == reading:
		r.changed = true
	case r.phase == kept && r.watched():
		m.drop(r, i)
	}
}

// pass is a session going live after r was asked.
func (m *model) pass(r *reply, i int) {
	switch {
	case r.phase == reading:
		r.passed = true
	case r.phase == kept && !r.watched():
		m.drop(r, i)
	}
}

func (m *model) forget(r *reply, i int) {
	switch r.phase {
	case reading:
		r.forgotAt = min(r.forgotAt, i)
	case kept:
		m.drop(r, i)
	}
}

func (m *model) drop(r *reply, i int) { r.phase, r.goneAt = gone, i }

func (m *model) budget(r *reply) time.Duration {
	if r.watched() {
		return m.limits[r.cache].Watched
	}
	return m.limits[r.cache].Unwatched
}

// breach is a step the contract does not allow, at the trace's seq.
type breach struct {
	seq  int
	what string
}

// checked is a trace run through the model, and what the checks need of it.
type checked struct {
	*model
	events []event
	// calls are each Get's calling and returned seqs.
	calls, returns map[int]int
	// floor is the earliest a session may have ended: its last event before its
	// stream ended or its node closed.
	floor  map[string]int
	closes map[string]int
	// counts are each session's counted seq.
	counts map[string]int
	// admitted are each cache's answers kept when they came back, which count
	// against its Max.
	admitted map[int][]*reply
}

func breaches(events []event, limits map[int]CacheLimits) []breach {
	c := &checked{model: newModel(limits), events: events, calls: map[int]int{}, returns: map[int]int{},
		floor: map[string]int{}, closes: map[string]int{}, counts: map[string]int{}, admitted: map[int][]*reply{}}
	last := map[string]int{}
	for i, e := range events {
		c.step(i, e)
		switch e.kind {
		case calling:
			c.calls[e.call] = i
		case returned:
			c.returns[e.call] = i
		case counted:
			c.counts[e.session] = i
		case ready, named, heard:
			last[e.session] = i
		case ended, closed:
			if _, ok := c.floor[e.session]; !ok {
				c.floor[e.session] = last[e.session]
			}
			if e.kind == closed {
				c.closes[e.session] = i
			}
		}
	}
	for _, r := range c.replies {
		if r.admitted {
			c.admitted[r.cache] = append(c.admitted[r.cache], r)
		}
	}
	var out []breach
	out = append(out, c.handedOut()...)
	out = append(out, c.askedAgain()...)
	out = append(out, c.toldOfChanges()...)
	out = append(out, c.toldOfSessions()...)
	return out
}

func (c *checked) seqOr(m map[int]int, call, otherwise int) int {
	if i, ok := m[call]; ok {
		return i
	}
	return otherwise
}

// handedOut: what every Get handed back.
func (c *checked) handedOut() []breach {
	var out []breach
	for i, e := range c.events {
		if e.kind != returned || e.cache == 0 {
			continue
		}
		asks := c.asks[e.call]
		switch {
		case len(asks) > 1:
			out = append(out, breach{i, fmt.Sprintf("Get %d asked %d times", e.call, len(asks))})
			continue
		case len(asks) == 1:
			if r := asks[0]; r.value != e.value || r.err != e.err {
				out = append(out, breach{i, fmt.Sprintf("Get %d handed back %q/%q, not its own answer %q/%q",
					e.call, e.value, e.err, r.value, r.err)})
			}
			continue
		case !isAnswer(e.err):
			// No node could be reached to ask.
			continue
		}
		if !c.handable(e, i) {
			out = append(out, breach{i, fmt.Sprintf("Get %d of %s handed out %q/%q, which was kept at no moment while it ran",
				e.call, e.read, e.value, e.err)})
		}
	}
	return out
}

// handable is whether some answer could be what the Get returning at i handed back.
func (c *checked) handable(e event, i int) bool {
	called := c.calls[e.call]
	for _, r := range c.reads[readOf{e.cache, e.read}] {
		if !r.ok || r.back < 0 || r.back > i || r.value != e.value || r.err != e.err {
			continue
		}
		if r.asked > called {
			return true
		}
		// Found being read, its asker's answer is the Get's own, unless it changed.
		if called < r.back && called < r.forgotAt && !r.changed {
			return true
		}
		at := max(called, r.back)
		if r.goneAt <= at {
			continue
		}
		// Stamped as late as it could have been: when its own Get returned.
		stamped := c.events[c.seqOr(c.returns, r.call, len(c.events)-1)].at
		if c.events[at].at.Sub(stamped) < c.budget(r) {
			return true
		}
	}
	return false
}

// askedAgain: a watched answer is asked again only once it may have gone.
func (c *checked) askedAgain() []breach {
	var out []breach
	for of, rs := range c.reads {
		for n := 1; n < len(rs); n++ {
			p, q := rs[n-1], rs[n]
			if q.call == p.call || !p.admitted || !p.watched() {
				continue
			}
			done, ok := c.returns[p.call]
			if !ok || done > c.calls[q.call] {
				continue
			}
			if c.mayHaveGone(p, q.asked) {
				continue
			}
			out = append(out, breach{q.asked, fmt.Sprintf("Get %d asked %s again while the answer read by Get %d was kept, watched on %.6s",
				q.call, of.read, p.call, p.session)})
		}
	}
	return out
}

// mayHaveGone is whether a watched answer may have gone before seq i: taking each
// step at the earliest it may have happened.
func (c *checked) mayHaveGone(p *reply, i int) bool {
	if p.goneAt <= p.back || c.namedBefore(p, i) {
		return true
	}
	if floor, ok := c.floor[p.session]; ok && floor < i {
		return true
	}
	return c.mayHaveLeft(p, i)
}

// mayHaveLeft is whether the cache may have let p go before i on its own account:
// forgotten, past Max, or past its budget.
func (c *checked) mayHaveLeft(p *reply, i int) bool {
	if c.forgotWithin(readOf{p.cache, p.read}, c.calls[p.call], i) || c.pastMax(p, i) {
		return true
	}
	return p.back >= 0 && p.back < i && c.events[min(i, len(c.events)-1)].at.Sub(c.events[p.back].at) >= c.budget(p)
}

// forgotWithin is whether a Forget of of may have run between seqs from and to: one
// still running at from, or begun before to.
func (c *checked) forgotWithin(of readOf, from, to int) bool {
	running := 0
	for j := 0; j < to && j < len(c.events); j++ {
		e := c.events[j]
		if e.cache != of.cache || e.read != of.read {
			continue
		}
		switch {
		case e.kind == forgetting && j > from:
			return true
		case e.kind == forgetting:
			running++
		case e.kind == forgot && j < from:
			running--
		}
	}
	return running > 0
}

// pastMax is whether the cache may have let p go to stay within Max before i: some
// answer kept after p was, at a moment the cache may have kept more than Max. Each is
// kept somewhere between its answer and its Get's return.
func (c *checked) pastMax(p *reply, i int) bool {
	limit := c.limits[p.cache].Max
	admitted := c.admitted[p.cache]
	if len(admitted) <= limit {
		return false
	}
	for _, q := range admitted {
		from, to := max(q.back, p.back), min(c.returnOf(q), i)
		if from < to && c.keptAcross(admitted, from, to) > limit {
			return true
		}
	}
	return false
}

// keptAcross is how many of admitted the cache may have kept at some moment between
// from and to: kept by to, and not surely let go by from.
func (c *checked) keptAcross(admitted []*reply, from, to int) int {
	n := 0
	for _, r := range admitted {
		if r.back < to && c.letGo(r) > from {
			n++
		}
	}
	return n
}

// letGo is the latest moment an admitted answer may still count against Max: the
// step that made it gone, or its Get's return, before which the Get lets go of what
// was forgotten or passed by while it read. An answer the model never makes gone may
// count until the end.
func (c *checked) letGo(r *reply) int {
	if r.goneAt == math.MaxInt {
		return math.MaxInt
	}
	return max(r.goneAt, c.returnOf(r))
}

func (c *checked) returnOf(r *reply) int { return c.seqOr(c.returns, r.call, len(c.events)) }

func (c *checked) namedBefore(p *reply, i int) bool {
	for j := p.asked; j < i; j++ {
		if e := c.events[j]; e.kind == named && e.session == p.session && contains(e.entries, p.entry) {
			return true
		}
	}
	return false
}

func contains(entries []uint64, entry uint64) bool {
	for _, e := range entries {
		if e == entry {
			return true
		}
	}
	return false
}

// notifiedIn is whether cache was told between seqs from and to.
func (c *checked) notifiedIn(cache, from, to int) bool {
	for j := from + 1; j < to && j < len(c.events); j++ {
		if e := c.events[j]; e.kind == notified && e.cache == cache {
			return true
		}
	}
	return false
}

// holding is whether p's entry is surely held on its session from when its session
// named it, or ended, at named, until to: never named before, nor let go since.
func (c *checked) holding(p *reply, named, to int) bool {
	if p.back >= 0 && p.back < to && !(p.ok && p.bound) {
		// Not bound: let go as soon as it came back.
		return false
	}
	return !c.namedBefore(p, named) && !c.mayHaveLeft(p, to)
}

// toldOfChanges: the reader is told when a session names an answer the cache holds
// there, or ends while it holds one.
func (c *checked) toldOfChanges() []breach {
	var out []breach
	toldAt := map[string]int{}
	for i := len(c.events) - 1; i >= 0; i-- {
		e := c.events[i]
		switch e.kind {
		case toldAll:
			toldAt[e.session] = i
		case named:
			d, ok := toldAt[e.session]
			if !ok {
				continue
			}
			for _, entry := range e.entries {
				p := c.bindings[e.session][entry]
				if p == nil || !c.holding(p, i, d) {
					continue
				}
				// A session that ended may have told it as it ended, at any moment since
				// it was read.
				from, until := i, d
				if cl, ok := c.closes[e.session]; ok {
					from, until = c.calls[p.call], max(d, cl)
				}
				if !c.notifiedIn(p.cache, from, until) {
					out = append(out, breach{i, fmt.Sprintf("%.6s named entry %d, held for Get %d of %s, and the reader was not told",
						e.session, entry, p.call, p.read)})
				}
			}
		case closed:
			for _, p := range c.bindings[e.session] {
				if !c.holding(p, i, i) {
					continue
				}
				if !c.notifiedIn(p.cache, c.calls[p.call], i) {
					out = append(out, breach{i, fmt.Sprintf("%.6s ended holding Get %d's answer of %s, and the reader was not told",
						e.session, p.call, p.read)})
				}
			}
		}
	}
	return out
}

// toldOfSessions: the reader is told when a session goes live while the cache holds
// an answer none watches.
func (c *checked) toldOfSessions() []breach {
	var out []breach
	for k, e := range c.events {
		if e.kind != counted {
			continue
		}
		since := c.ready[e.session]
		for _, p := range c.replies {
			done, ok := c.returns[p.call]
			// An answer read on a session is watched there or never kept.
			if !ok || p.session != "" || p.asked >= since || !p.ok || p.changed || c.mayNeverBeKept(p) || !c.stillCached(p, k) {
				continue
			}
			// The reader is told once p is back, after the first session that passed it
			// went live.
			if !c.notifiedIn(p.cache, max(p.back, c.mayBePassedFrom(p, since)), max(k, done)) {
				out = append(out, breach{k, fmt.Sprintf("%.6s went live while Get %d's unwatched answer of %s was cached, and the reader was not told",
					e.session, p.call, p.read)})
			}
		}
	}
	return out
}

// mayNeverBeKept is whether p, unwatched, may be an answer the cache never kept: its
// Get's second look after the read it found came back and was not kept, read
// without the cache.
func (c *checked) mayNeverBeKept(p *reply) bool {
	called := c.calls[p.call]
	for _, r := range c.reads[readOf{p.cache, p.read}] {
		if r.call != p.call && r.back > called && r.back < p.asked && (!r.admitted || r.session == "" && c.mayHavePassed(r)) {
			return true
		}
	}
	return false
}

// mayHavePassed is whether a session may have gone live while r, unwatched, was read,
// so the cache may not have kept it: one readied before r came back and not counted
// before its Get began.
func (c *checked) mayHavePassed(r *reply) bool {
	began := c.calls[r.call]
	for s, at := range c.ready {
		if counted, ok := c.counts[s]; at < r.back && (!ok || counted > began) {
			return true
		}
	}
	return false
}

// stillCached is whether p, unwatched, is surely still what its cache holds for its
// read at i: no other Get of it asked since, nor did the cache let it go, nor was it
// forgotten before it landed.
func (c *checked) stillCached(p *reply, i int) bool {
	for _, r := range c.reads[readOf{p.cache, p.read}] {
		if r != p && r.asked > p.asked && c.calls[r.call] < i {
			return false
		}
	}
	return !c.pastMax(p, i) && !c.forgotWithin(readOf{p.cache, p.read}, c.calls[p.call], max(i, p.back))
}

// mayBePassedFrom is the earliest a session may have gone live and passed p, given that
// one readied at since surely did. A session goes live at a moment between its ready
// and its counted, so one readied earlier and not counted before p's Get began may
// have gone live first. Whichever did lets p go and tells the reader, once, and later
// sessions find nothing to tell of.
func (c *checked) mayBePassedFrom(p *reply, since int) int {
	began := c.calls[p.call]
	from := since
	for s, r := range c.ready {
		if at, ok := c.counts[s]; r < from && (!ok || at > began) {
			from = r
		}
	}
	return from
}

// holdsToContract fails t with every breach of the contract tr shows.
func holdsToContract(t testing.TB, tr *trace) {
	t.Helper()
	events, limits := tr.snapshot()
	found := breaches(events, limits)
	if len(found) == 0 {
		return
	}
	var b strings.Builder
	for _, f := range found {
		fmt.Fprintf(&b, "\nat %d: %s", f.seq, f.what)
	}
	b.WriteString("\n\ntrace:")
	for _, line := range around(events, found) {
		b.WriteString("\n" + line)
	}
	t.Errorf("the cache broke its contract:%s", b.String())
}

// around is the trace near each breach, or all of it when short.
func around(events []event, found []breach) []string {
	show := make([]bool, len(events))
	for _, f := range found {
		for j := max(0, f.seq-40); j < min(len(events), f.seq+10); j++ {
			show[j] = true
		}
	}
	var out []string
	skipped := false
	for i, e := range events {
		if !show[i] && len(events) > 400 {
			skipped = true
			continue
		}
		if skipped {
			out = append(out, "  ...")
			skipped = false
		}
		out = append(out, fmt.Sprintf("  %4d %s", i, e))
	}
	return out
}
