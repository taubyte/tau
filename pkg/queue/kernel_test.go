package queue

import (
	"bytes"
	"cmp"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	queuev1 "github.com/taubyte/tau/pkg/proto/gen/tau/queue/v1"
	"github.com/taubyte/tau/pkg/raft"
)

// kernel rechecks the queue's promises from outside it. It reads what each call
// asked and was answered, the store's state after every write, and the clock the
// test sets, and decides nothing a queue decides: it builds no key and parses none
// with the queue's code, and repeats none of its transitions.
//
//   - a queue runs with the config it was opened with, its zero values read as
//     Config documents them;
//   - an item enters a queue by a push of that id and payload, or from the queue
//     whose dead letter it is, as that queue lets it go, and no push takes a
//     bounded queue past its MaxBytes;
//   - an item is in one place, its index names that place, and what a queue says it
//     holds is its items' payloads;
//   - an item is claimed by a Claim, once due, until one visibility timeout after
//     the claim, one attempt more than before and never past the queue's maximum;
//   - a claim ends by its own Ack or Nack, or by its deadline passing, and an item
//     whose attempts are spent goes to the dead letter and nowhere else;
//   - an item back from a claim is ready the retry delay after the claim failed: at
//     its deadline, or at the Nack; an item buried is ready in the dead letter from
//     its burial;
//   - a ready item leaves by Remove, by Expire past its age or past its size budget
//     and never the newest, or by Retire into the dead letter;
//   - every answer agrees with the store: a delivery is the claim written, an Ack
//     or Nack that succeeded ended its claim, a pushed id is held, and a queue that
//     answers it has nothing due has nothing due.
//
// The last checks of the list, and the size budget of an Expire, hold only for a
// call nobody else's ran beside, so the kernel makes them only then. The clock may
// move while a call is in flight: a time a call read lies between the earliest
// start of the calls in flight and the clock at the write.
type kernel struct {
	t     testing.TB
	clock *testClock

	mu      sync.Mutex
	configs map[string]Config
	planted map[string]bool
	state   view
	writes  uint64
	flight  map[*running]bool

	pushing  map[pushed]int
	claiming map[string]int
	settling map[settle]int
	removing map[slot]int
	expiring map[string][]budget
	retiring map[string][]time.Duration

	created map[slot]uint64
	removed map[slot]uint64
	handed  map[string]*handed
	ended   map[string]ending
	dropped map[string]int
	retired map[string]int
	moves   map[move]int
}

// move is one way an item went that the kernel let pass.
type move string

const (
	movePushed   move = "pushed"
	moveFell     move = "into the dead letter"
	moveClaimed  move = "claimed"
	moveReturned move = "back from a claim"
	moveAcked    move = "acked"
	moveBuried   move = "buried from a claim"
	moveRemoved  move = "removed"
	moveExpired  move = "expired"
	moveRetired  move = "retired"
)

// slot is one id in one queue.
type slot struct{ queue, id string }

// stored is an item as the store holds it.
type stored struct {
	key      string
	claimed  bool
	at       int64
	data     []byte
	attempts uint32
	deadline int64
	token    string
}

func (s stored) same(o stored) bool {
	return s.key == o.key && s.token == o.token && s.attempts == o.attempts &&
		s.deadline == o.deadline && bytes.Equal(s.data, o.data)
}

// view is what the store held after one write.
type view struct {
	items map[slot]stored
	held  map[string]int64
}

// pushed is one payload a push in flight may add.
type pushed struct {
	slot slot
	data string
}

// handed is a claim the store recorded, by its token.
type handed struct {
	slot     slot
	data     []byte
	attempt  uint32
	deadline int64
	answered bool
}

// ending is how a claim ended.
type ending int

const (
	acked ending = iota + 1
	failed
)

// settle is an Ack or a Nack in flight, of one claim.
type settle struct {
	token string
	how   ending
}

// budget is an Expire in flight.
type budget struct {
	age  time.Duration
	size int64
	run  *running
}

// running is one call in flight: the clock as it began, and whether another call
// ran beside it.
type running struct {
	at     int64
	shared bool
}

// span is the times a write's call may have read from the clock.
type span struct{ from, to int64 }

// stateReader is the store as the kernel reads it, past any fault the test planted.
type stateReader interface {
	Get(key string) ([]byte, bool)
	Keys(prefix string) ([]string, error)
}

func newKernel(t testing.TB, clock *testClock) *kernel {
	return &kernel{
		t:        t,
		clock:    clock,
		configs:  map[string]Config{},
		planted:  map[string]bool{},
		state:    view{items: map[slot]stored{}, held: map[string]int64{}},
		flight:   map[*running]bool{},
		pushing:  map[pushed]int{},
		claiming: map[string]int{},
		settling: map[settle]int{},
		removing: map[slot]int{},
		expiring: map[string][]budget{},
		retiring: map[string][]time.Duration{},
		created:  map[slot]uint64{},
		removed:  map[slot]uint64{},
		handed:   map[string]*handed{},
		ended:    map[string]ending{},
		dropped:  map[string]int{},
		retired:  map[string]int{},
		moves:    map[move]int{},
	}
}

func (k *kernel) refuse(format string, args ...any) {
	k.t.Helper()
	k.t.Errorf("kernel, write %d: "+format, append([]any{k.writes}, args...)...)
}

func (k *kernel) plant(key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.planted[key] = true
}

// writing holds the kernel across one write, so the state before it and after it
// are one write apart.
func (k *kernel) writing() { k.mu.Lock() }

// wrote checks the state one write left, and every item's move from the state before.
func (k *kernel) wrote(r stateReader) {
	defer k.mu.Unlock()
	k.writes++
	after, ok := k.read(r)
	if !ok {
		return
	}
	when := k.span()
	for s, b := range k.state.items {
		a, held := after.items[s]
		switch {
		case !held:
			k.leave(s, b, after, when.to)
		case b.same(a):
		case !b.claimed && a.claimed:
			k.claim(s, b, a, when)
		case b.claimed && !a.claimed:
			k.giveBack(s, b, a, when)
		default:
			k.refuse("%v moved from %q to %q, which nothing does", s, b.key, a.key)
		}
	}
	pushedInto := map[string]bool{}
	for s, a := range after.items {
		if _, was := k.state.items[s]; !was && k.arrive(s, a, after, when) {
			pushedInto[s.queue] = true
		}
	}
	for name := range pushedInto {
		bound, n := k.configs[name].MaxBytes, after.held[name]
		if bound > 0 && n > bound && n > k.state.held[name] {
			k.refuse("a push took queue %q from %d to %d bytes, past its bound of %d", name, k.state.held[name], n, bound)
		}
	}
	k.state = after
}

// span is from the earliest start of the calls in flight to the clock now.
func (k *kernel) span() span {
	now := k.clock.now().UnixNano()
	when := span{now, now}
	for r := range k.flight {
		when.from = min(when.from, r.at)
	}
	return when
}

// read is the store's state under the queues' root, the keys a test planted left out.
func (k *kernel) read(r stateReader) (view, bool) {
	v := view{items: map[slot]stored{}, held: map[string]int64{}}
	keys, err := r.Keys("queue/")
	if err != nil {
		k.refuse("the store cannot be listed: %v", err)
		return v, false
	}
	index := map[slot]string{}
	for _, key := range keys {
		if k.planted[key] {
			continue
		}
		if raw, ok := r.Get(key); ok {
			k.file(v, index, key, raw)
		}
	}

	for s, it := range v.items {
		if index[s] != it.key {
			k.refuse("%v is held under %q and indexed at %q", s, it.key, index[s])
		}
	}
	for s, key := range index {
		if _, ok := v.items[s]; !ok {
			k.refuse("%v is indexed at %q, which holds nothing", s, key)
		}
	}

	sums := map[string]int64{}
	for s, it := range v.items {
		sums[s.queue] += int64(len(it.data))
	}
	for name, n := range v.held {
		if sums[name] != n {
			k.refuse("queue %q says it holds %d bytes and its items hold %d", name, n, sums[name])
		}
	}
	for name, sum := range sums {
		if _, said := v.held[name]; !said && sum != 0 {
			k.refuse("queue %q says nothing of what it holds and its items hold %d", name, sum)
		}
	}
	return v, true
}

// file reads one key of the layout the package documents:
// queue/<name>/{held, index/<id>, ready/<at>/<id>, claimed/<deadline>/<id>}.
func (k *kernel) file(v view, index map[slot]string, key string, raw []byte) {
	parts := strings.Split(key, "/")
	if len(parts) < 3 {
		k.refuse("%q is not a key of the layout", key)
		return
	}
	name, ok := unescaped(parts[1])
	if !ok {
		k.refuse("%q names no queue", key)
		return
	}
	switch {
	case parts[2] == "held" && len(parts) == 3:
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil || n < 0 {
			k.refuse("%q holds %q, not a size", key, raw)
			return
		}
		v.held[name] = n
	case parts[2] == "index" && len(parts) == 4:
		id, ok := unescaped(parts[3])
		if !ok {
			k.refuse("%q names no id", key)
			return
		}
		index[slot{name, id}] = string(raw)
	case (parts[2] == "ready" || parts[2] == "claimed") && len(parts) == 5:
		k.item(v, name, parts, key, raw)
	default:
		k.refuse("%q is not a key of the layout", key)
	}
}

func (k *kernel) item(v view, name string, parts []string, key string, raw []byte) {
	at, err := strconv.ParseInt(parts[3], 10, 64)
	if len(parts[3]) != 20 || err != nil {
		k.refuse("%q has no time in it", key)
		return
	}
	id, ok := unescaped(parts[4])
	if !ok {
		k.refuse("%q names no id", key)
		return
	}
	var m queuev1.Record
	if err := m.UnmarshalVT(raw); err != nil {
		k.refuse("%q holds no record: %v", key, err)
		return
	}
	if m.Id != id {
		k.refuse("%q holds the record of %q", key, m.Id)
	}
	it := stored{key: key, claimed: parts[2] == "claimed", at: at, data: m.Data, attempts: m.Attempts, deadline: m.Deadline, token: m.Token}
	switch {
	case it.claimed && (m.Token == "" || m.Deadline != at):
		k.refuse("%q is claimed until %d with token %q", key, m.Deadline, m.Token)
	case !it.claimed && m.DeliverAt != at:
		k.refuse("%q is ready at %d", key, m.DeliverAt)
	}
	if cfg, ok := k.configs[name]; ok && m.Attempts > cfg.MaxAttempts {
		k.refuse("%q was delivered %d times, past its %d attempts", key, m.Attempts, cfg.MaxAttempts)
	}
	s := slot{name, id}
	if was, ok := v.items[s]; ok {
		k.refuse("%v is held twice, under %q and %q", s, was.key, key)
	}
	v.items[s] = it
}

// unescaped reverses the %XX escaping of a key segment.
func unescaped(seg string) (string, bool) {
	if seg == "" {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		if seg[i] != '%' {
			b.WriteByte(seg[i])
			continue
		}
		if i+2 >= len(seg) {
			return "", false
		}
		n, err := strconv.ParseUint(seg[i+1:i+3], 16, 8)
		if err != nil {
			return "", false
		}
		b.WriteByte(byte(n))
		i += 2
	}
	return b.String(), true
}

// arrive is an item the write added. It says whether a push brought it.
func (k *kernel) arrive(s slot, a stored, after view, when span) bool {
	if a.claimed || a.attempts != 0 {
		k.refuse("%v arrived at %q with %d attempts", s, a.key, a.attempts)
		return false
	}
	if k.pushing[pushed{s, string(a.data)}] > 0 {
		delay := k.configs[s.queue].Delay
		if from, to := later(when.from, delay), later(when.to, delay); a.at < from || a.at > to {
			k.refuse("%v was pushed ready at %d, not after its delay at %d to %d", s, a.at, from, to)
			return true
		}
		k.created[s] = k.writes
		k.moves[movePushed]++
		return true
	}
	for name, cfg := range k.configs {
		from := slot{name, s.id}
		was, held := k.state.items[from]
		_, still := after.items[from]
		if cfg.DeadLetter == s.queue && held && !still && bytes.Equal(was.data, a.data) {
			if a.at < when.from || a.at > when.to {
				k.refuse("%v fell into the dead letter ready at %d, not at its burial from %d to %d", s, a.at, when.from, when.to)
				return false
			}
			k.moves[moveFell]++
			return false
		}
	}
	k.refuse("%v arrived with no push of it in flight and from no queue it is the dead letter of", s)
	return false
}

// leave is an item the write took out of its queue.
func (k *kernel) leave(s slot, b stored, after view, now int64) {
	cfg, known := k.configs[s.queue]
	if !known {
		k.refuse("%v left queue %q, which nobody opened", s, s.queue)
		return
	}
	_, dead := after.items[slot{cfg.DeadLetter, s.id}]
	if b.claimed {
		over := b.deadline <= now || k.settling[settle{b.token, failed}] > 0
		switch {
		case k.settling[settle{b.token, acked}] > 0:
			k.ended[b.token] = acked
			k.moves[moveAcked]++
		case over && b.attempts >= cfg.MaxAttempts && dead:
			k.ended[b.token] = failed
			k.moves[moveBuried]++
		case over && b.attempts >= cfg.MaxAttempts:
			k.refuse("%v spent its %d attempts and is not in the dead letter %q", s, cfg.MaxAttempts, cfg.DeadLetter)
		default:
			k.refuse("%v left its claim %q unacknowledged, with %d of %d attempts made and its deadline %d ahead", s, b.token, b.attempts, cfg.MaxAttempts, b.deadline)
		}
		return
	}
	switch {
	case k.removing[s] > 0:
		k.removed[s] = k.writes
		k.moves[moveRemoved]++
	case k.expires(s.queue, b, now):
		k.dropped[s.queue]++
		k.moves[moveExpired]++
	case dead && k.retires(s.queue, b, now):
		k.retired[s.queue]++
		k.moves[moveRetired]++
	case len(k.expiring[s.queue]) > 0:
		k.refuse("%v left ready within the budget of every Expire on %q in flight", s, s.queue)
	default:
		k.refuse("%v left ready with no Remove, Expire or Retire in flight that could take it", s)
	}
}

// expires says whether an Expire in flight may drop b. A size budget is judged
// against the state before the write only when the Expire ran alone, for only then
// is that the state it read.
func (k *kernel) expires(name string, b stored, now int64) bool {
	for _, e := range k.expiring[name] {
		switch {
		case e.age > 0 && b.at < now-int64(e.age):
			return true
		case e.size <= 0:
		case e.run.shared || k.beyond(name, b, e.size):
			return true
		}
	}
	return false
}

// beyond says whether b is past a size budget: its queue's ready items newest
// first, the payloads up to and including its own outgrow size, and it is not the
// newest.
func (k *kernel) beyond(name string, b stored, size int64) bool {
	var ready []stored
	for s, it := range k.state.items {
		if s.queue == name && !it.claimed {
			ready = append(ready, it)
		}
	}
	slices.SortFunc(ready, func(x, y stored) int {
		return cmp.Or(cmp.Compare(y.at, x.at), strings.Compare(y.key, x.key))
	})
	var sum int64
	for i, it := range ready {
		sum += int64(len(it.data))
		if it.key == b.key {
			return i > 0 && sum > size
		}
	}
	return false
}

func (k *kernel) retires(name string, b stored, now int64) bool {
	for _, age := range k.retiring[name] {
		if age > 0 && b.at < now-int64(age) {
			return true
		}
	}
	return false
}

// claim is a ready item the write handed out.
func (k *kernel) claim(s slot, b, a stored, when span) {
	vt := k.configs[s.queue].VisibilityTimeout
	switch {
	case k.claiming[s.queue] == 0:
		k.refuse("%v was claimed with no Claim on %q in flight", s, s.queue)
	case b.at > when.to:
		k.refuse("%v was claimed at %d, before it was due at %d", s, when.to, b.at)
	case a.attempts != b.attempts+1:
		k.refuse("%v was claimed from attempt %d to %d", s, b.attempts, a.attempts)
	case a.deadline <= when.from:
		k.refuse("%v was claimed at %d until %d, which is past", s, when.from, a.deadline)
	case a.deadline < later(when.from, vt) || a.deadline > later(when.to, vt):
		k.refuse("%v was claimed until %d, not the visibility timeout %v after its claim from %d to %d", s, a.deadline, vt, when.from, when.to)
	case !bytes.Equal(a.data, b.data):
		k.refuse("%v was claimed with a payload it was not pushed with", s)
	case k.handed[a.token] != nil:
		k.refuse("%v was claimed under token %q, which was handed out before", s, a.token)
	default:
		k.handed[a.token] = &handed{slot: s, data: a.data, attempt: a.attempts, deadline: a.deadline}
		k.moves[moveClaimed]++
	}
}

// giveBack is a claimed item the write made ready again.
func (k *kernel) giveBack(s slot, b, a stored, when span) {
	cfg := k.configs[s.queue]
	expired := b.deadline <= when.to
	nacked := k.settling[settle{b.token, failed}] > 0
	wait := retryWait(cfg, b.attempts)
	switch {
	case !expired && !nacked:
		k.refuse("%v was taken from its claim %q before its deadline %d, with no Nack of it", s, b.token, b.deadline)
	case b.attempts >= cfg.MaxAttempts:
		k.refuse("%v spent its %d attempts and came back ready instead of going to the dead letter", s, cfg.MaxAttempts)
	case a.attempts != b.attempts || !bytes.Equal(a.data, b.data):
		k.refuse("%v came back changed", s)
	case !(expired && retried(a.at, span{b.deadline, b.deadline}, wait)) && !(nacked && retried(a.at, when, wait)):
		k.refuse("%v came back ready at %d, not %v after its claim until %d failed", s, a.at, time.Duration(wait), b.deadline)
	default:
		k.ended[b.token] = failed
		k.moves[moveReturned]++
	}
}

// retryWait is the wait after failed attempt n as Config documents it:
// RetryInterval × RetryFactor^(n-1), a factor of zero being one, and at most
// RetryCeiling when one is set.
func retryWait(cfg Config, n uint32) float64 {
	if cfg.RetryInterval <= 0 {
		return 0
	}
	wait := float64(cfg.RetryInterval) * math.Pow(factorOf(cfg), float64(n)-1)
	if cfg.RetryCeiling > 0 {
		wait = math.Min(wait, float64(cfg.RetryCeiling))
	}
	return wait
}

// factorOf is the retry factor, zero read as one.
func factorOf(cfg Config) float64 {
	if cfg.RetryFactor == 0 {
		return 1
	}
	return cfg.RetryFactor
}

// declared is cfg with the zero values Config documents filled in, as the kernel
// reads them. The retry factor stays as given, for factorOf reads it.
func declared(cfg Config) Config {
	if cfg.VisibilityTimeout == 0 {
		cfg.VisibilityTimeout = 30 * time.Second
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = 5
	}
	if cfg.DeadLetter == "" {
		cfg.DeadLetter = cfg.Name + "/dead"
	}
	return cfg
}

// agrees says whether a queue running with got keeps the promises the kernel reads
// in want.
func agrees(got, want Config) bool {
	return got.Name == want.Name && got.VisibilityTimeout == want.VisibilityTimeout &&
		got.Delay == want.Delay && got.MaxAttempts == want.MaxAttempts &&
		got.RetryInterval == want.RetryInterval && factorOf(got) == factorOf(want) &&
		got.RetryCeiling == want.RetryCeiling && got.DeadLetter == want.DeadLetter &&
		got.MaxBytes == want.MaxBytes
}

// retried says whether at is wait after a failure within failed, up to the
// rounding of a float at that size, and held at the end of time.
func retried(at int64, failed span, wait float64) bool {
	const slack = 4e3
	lo := math.Min(float64(failed.from)+wait-slack, math.MaxInt64)
	hi := float64(failed.to) + wait + slack
	return float64(at) >= lo && float64(at) <= hi
}

// later is t+d, held at the end of time rather than wrapping past it.
func later(t int64, d time.Duration) int64 {
	if d > 0 && t > math.MaxInt64-int64(d) {
		return math.MaxInt64
	}
	return t + int64(d)
}

// call is one call the kernel was told of before it was made.
type call struct {
	queue string
	start uint64
	run   *running
}

func (k *kernel) begin(name string) call {
	r := &running{at: k.clock.now().UnixNano(), shared: len(k.flight) > 0}
	for o := range k.flight {
		o.shared = true
	}
	k.flight[r] = true
	return call{queue: name, start: k.writes, run: r}
}

// end finishes a call and says whether it ran alone.
func (k *kernel) end(c call) bool {
	delete(k.flight, c.run)
	return !c.run.shared
}

// watch is q, opened with cfg, under the kernel. The kernel holds q to cfg as it
// reads Config's documented defaults, not to what q says it runs with.
func (k *kernel) watch(cfg Config, q *Queue) *watched {
	k.mu.Lock()
	defer k.mu.Unlock()
	want := declared(cfg)
	if got := q.Config(); !agrees(got, want) {
		k.refuse("queue %q runs with %+v, and was opened with %+v, which reads %+v", want.Name, got, cfg, want)
	}
	k.configs[want.Name] = want
	return &watched{Queue: q, k: k, declared: want}
}

// pushCall is a push in flight, with which of its ids the queue held as it began.
type pushCall struct {
	call
	items []pushed
	held  map[slot]bool
}

func (k *kernel) beforePush(name string, items []Item) pushCall {
	k.mu.Lock()
	defer k.mu.Unlock()
	c := pushCall{call: k.begin(name), held: map[slot]bool{}}
	for _, item := range items {
		p := pushed{slot{name, item.ID}, string(item.Data)}
		c.items = append(c.items, p)
		k.pushing[p]++
		_, c.held[p.slot] = k.state.items[p.slot]
	}
	return c
}

func (k *kernel) afterPush(c pushCall, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.end(c.call)
	for _, p := range c.items {
		if k.pushing[p]--; k.pushing[p] == 0 {
			delete(k.pushing, p)
		}
	}
	if err != nil {
		return
	}
	for _, p := range c.items {
		if !c.held[p.slot] && k.created[p.slot] <= c.start {
			k.refuse("Push of %v succeeded, and the queue neither held it nor took it", p.slot)
		}
	}
}

func (k *kernel) beforeClaim(name string) call {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.claiming[name]++
	return k.begin(name)
}

func (k *kernel) afterClaim(c call, d Delivery, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	alone := k.end(c)
	k.claiming[c.queue]--
	switch {
	case err == nil:
		h := k.handed[d.Token]
		switch {
		case h == nil:
			k.refuse("Claim on %q answered %q under token %q, which no write claimed", c.queue, d.ID, d.Token)
		case h.answered:
			k.refuse("Claim on %q answered token %q twice", c.queue, d.Token)
		case h.slot != (slot{c.queue, d.ID}) || !bytes.Equal(h.data, d.Data) || h.attempt != d.Attempt || h.deadline != d.Deadline.UnixNano():
			k.refuse("Claim on %q answered %q attempt %d until %d, and the store claimed %v attempt %d until %d",
				c.queue, d.ID, d.Attempt, d.Deadline.UnixNano(), h.slot, h.attempt, h.deadline)
		default:
			h.answered = true
		}
	case errors.Is(err, ErrNoItem) && alone:
		for s, it := range k.state.items {
			if s.queue == c.queue && !it.claimed && it.at <= c.run.at {
				k.refuse("Claim on %q answered that nothing is due, and %v has been due since %d", c.queue, s, it.at)
			}
		}
	}
}

func (k *kernel) beforeSettle(name string, d Delivery, how ending) call {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.settling[settle{d.Token, how}]++
	return k.begin(name)
}

func (k *kernel) afterSettle(c call, d Delivery, how ending, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.end(c)
	key := settle{d.Token, how}
	if k.settling[key]--; k.settling[key] == 0 {
		delete(k.settling, key)
	}
	if err == nil && k.ended[d.Token] != how {
		k.refuse("settling %q's claim %q on %q succeeded, and the claim did not end by it", d.ID, d.Token, c.queue)
	}
}

func (k *kernel) beforeRemove(name, id string) call {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.removing[slot{name, id}]++
	return k.begin(name)
}

func (k *kernel) afterRemove(c call, id string, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.end(c)
	s := slot{c.queue, id}
	if k.removing[s]--; k.removing[s] == 0 {
		delete(k.removing, s)
	}
	if err == nil && k.removed[s] <= c.start {
		k.refuse("Remove of %v succeeded, and the item did not leave", s)
	}
}

func (k *kernel) beforeSweep(name string) call {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.begin(name)
}

func (k *kernel) afterSweep(c call, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.end(c) || err != nil {
		return
	}
	for s, it := range k.state.items {
		if s.queue == c.queue && it.claimed && it.deadline <= c.run.at {
			k.refuse("Sweep of %q succeeded, and %v is still claimed past its deadline %d", c.queue, s, it.deadline)
		}
	}
}

// passCall is an Expire or a Retire in flight, with what its queue had lost that way
// as it began.
type passCall struct {
	call
	before int
}

func (k *kernel) beforeExpire(name string, age time.Duration, size int64) passCall {
	k.mu.Lock()
	defer k.mu.Unlock()
	c := passCall{call: k.begin(name), before: k.dropped[name]}
	k.expiring[name] = append(k.expiring[name], budget{age, size, c.run})
	return c
}

func (k *kernel) afterExpire(c passCall, age time.Duration, size int64, n int, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	alone := k.end(c.call)
	k.expiring[c.queue] = without(k.expiring[c.queue], budget{age, size, c.run})
	if err == nil && alone && k.dropped[c.queue]-c.before != n {
		k.refuse("Expire on %q answered %d dropped, and %d left", c.queue, n, k.dropped[c.queue]-c.before)
	}
}

func (k *kernel) beforeRetire(name string, age time.Duration) passCall {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.retiring[name] = append(k.retiring[name], age)
	return passCall{call: k.begin(name), before: k.retired[name]}
}

func (k *kernel) afterRetire(c passCall, age time.Duration, n int, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	alone := k.end(c.call)
	k.retiring[c.queue] = without(k.retiring[c.queue], age)
	if err == nil && alone && k.retired[c.queue]-c.before != n {
		k.refuse("Retire on %q answered %d moved, and %d moved", c.queue, n, k.retired[c.queue]-c.before)
	}
}

// without is s less one v.
func without[T comparable](s []T, v T) []T {
	for i, x := range s {
		if x == v {
			return append(s[:i:i], s[i+1:]...)
		}
	}
	return s
}

// watched is a queue whose every call the kernel is told of, before it is made and
// with its answer.
type watched struct {
	*Queue
	k        *kernel
	declared Config
}

func (w *watched) name() string { return w.declared.Name }

func (w *watched) Push(id string, data []byte) error {
	return w.PushWith([]Item{{ID: id, Data: data}})
}

func (w *watched) PushWith(items []Item, also ...raft.BatchOp) error {
	c := w.k.beforePush(w.name(), items)
	err := w.Queue.PushWith(items, also...)
	w.k.afterPush(c, err)
	return err
}

func (w *watched) Claim() (Delivery, error) {
	c := w.k.beforeClaim(w.name())
	d, err := w.Queue.Claim()
	w.k.afterClaim(c, d, err)
	return d, err
}

func (w *watched) Ack(d Delivery) error {
	c := w.k.beforeSettle(w.name(), d, acked)
	err := w.Queue.Ack(d)
	w.k.afterSettle(c, d, acked, err)
	return err
}

func (w *watched) Nack(d Delivery) error {
	c := w.k.beforeSettle(w.name(), d, failed)
	err := w.Queue.Nack(d)
	w.k.afterSettle(c, d, failed, err)
	return err
}

func (w *watched) Remove(id string) error {
	c := w.k.beforeRemove(w.name(), id)
	err := w.Queue.Remove(id)
	w.k.afterRemove(c, id, err)
	return err
}

func (w *watched) Sweep() error {
	c := w.k.beforeSweep(w.name())
	err := w.Queue.Sweep()
	w.k.afterSweep(c, err)
	return err
}

func (w *watched) Expire(age time.Duration, size int64) (int, error) {
	c := w.k.beforeExpire(w.name(), age, size)
	n, err := w.Queue.Expire(age, size)
	w.k.afterExpire(c, age, size, n, err)
	return n, err
}

func (w *watched) Retire(age time.Duration) (int, error) {
	c := w.k.beforeRetire(w.name(), age)
	n, err := w.Queue.Retire(age)
	w.k.afterRetire(c, age, n, err)
	return n, err
}

func (w *watched) Dead() (*watched, error) {
	q, err := w.Queue.Dead()
	if err != nil {
		return nil, err
	}
	return w.k.watch(Config{Name: w.declared.DeadLetter}, q), nil
}
