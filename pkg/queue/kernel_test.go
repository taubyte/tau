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
// asked and was answered, the store's state after every write decoded by its own
// reading of the documented layout, and the clock the test sets. It builds no key
// with the queue's code and repeats none of its transitions.
//
// A check against the state a call read is made only for a call nobody else's ran
// beside, for only then is the state before its write the state it read. Where
// several calls in flight, or several configs of one name, could explain a write,
// any of them will do. A time a call read lies between the earliest start of the
// calls in flight and the clock at the write.
type kernel struct {
	t     testing.TB
	clock *testClock

	mu      sync.Mutex
	configs map[string][]Config
	planted map[string]bool
	state   view
	writes  uint64
	flight  map[*running]bool

	pushing  map[pushed]int
	claiming map[string][]*running
	settling map[settle]int
	removing map[slot]int
	sweeping map[string]int
	opening  map[starting]int
	expiring map[string][]budget
	retiring map[string][]time.Duration

	created map[slot]uint64
	made    map[opening]uint64
	removed map[slot]uint64
	handed  map[claimOf]*handed
	ended   map[claimOf]ending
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

	moveRemembered move = "remembered past its ack"
	moveForgotten  move = "forgotten"

	moveStarted move = "started as a run"
	moveRepeat  move = "started again inside its window"
	moveClosed  move = "past its window to start"
)

// slot is one item of one queue: its id, and its run for one of a run.
type slot struct {
	queue, id string
	run       uint64
}

func (s slot) String() string {
	if s.run == 0 {
		return "{" + s.queue + " " + s.id + "}"
	}
	return "{" + s.queue + " " + s.id + " run " + strconv.FormatUint(s.run, 10) + "}"
}

// opening is one id of one queue a start names.
type opening struct{ queue, id string }

// window is a start a queue holds: the run a start of its id is, until a time.
type window struct {
	key   string
	until int64
	run   uint64
}

type stored struct {
	key      string
	claimed  bool
	at       int64
	data     []byte
	attempts uint32
	deadline int64
	token    string
	remember int64
}

func (s stored) same(o stored) bool {
	return s.key == o.key && s.token == o.token && s.attempts == o.attempts &&
		s.deadline == o.deadline && s.remember == o.remember && bytes.Equal(s.data, o.data)
}

// mark is an acked id a queue still holds, until a time.
type mark struct {
	key   string
	until int64
}

// view is what the store held after one write.
type view struct {
	items  map[slot]stored
	marks  map[slot]mark
	starts map[opening]window
	held   map[string]int64
	runs   uint64
}

// pushed is one payload a push in flight may add, to be remembered until a time.
type pushed struct {
	slot     slot
	data     string
	remember int64
}

// starting is one Start in flight: the payload its run's first item carries, and the
// time it holds its window until.
type starting struct {
	at    opening
	data  string
	until int64
}

// claimOf names one delivery. A token is unique only among one item's deliveries.
type claimOf struct {
	slot  slot
	token string
}

type handed struct {
	data     []byte
	attempt  uint32
	deadline int64
	answered bool
}

// ending is a set of the ways a claim may have ended: both, where the kernel
// cannot tell an Ack from a burial.
type ending int

const (
	acked ending = 1 << iota
	failed
)

// settle is an Ack or a Nack in flight.
type settle struct {
	claim claimOf
	how   ending
}

// budget is an Expire in flight.
type budget struct {
	age  time.Duration
	size int64
	run  *running
}

// running is one call in flight: the config of the queue value it was made on, the
// clock as it began, and whether another call ran beside it.
type running struct {
	cfg    Config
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
		configs:  map[string][]Config{},
		planted:  map[string]bool{},
		state:    newView(),
		flight:   map[*running]bool{},
		pushing:  map[pushed]int{},
		claiming: map[string][]*running{},
		settling: map[settle]int{},
		removing: map[slot]int{},
		sweeping: map[string]int{},
		opening:  map[starting]int{},
		expiring: map[string][]budget{},
		retiring: map[string][]time.Duration{},
		created:  map[slot]uint64{},
		made:     map[opening]uint64{},
		removed:  map[slot]uint64{},
		handed:   map[claimOf]*handed{},
		ended:    map[claimOf]ending{},
		dropped:  map[string]int{},
		retired:  map[string]int{},
		moves:    map[move]int{},
	}
}

func newView() view {
	return view{items: map[slot]stored{}, marks: map[slot]mark{}, starts: map[opening]window{}, held: map[string]int64{}}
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
		bound, n := k.bound(name), after.held[name]
		if bound > 0 && n > bound && n > k.state.held[name] {
			k.refuse("a push took queue %q from %d to %d bytes, past its bound of %d", name, k.state.held[name], n, bound)
		}
	}
	k.remembered(after, when)
	k.opened(after, when)
	k.state = after
}

// remembered checks the done marks one write left: a mark comes only from the ack of
// an item pushed with a time still ahead, at that time, and goes only once its time
// has come, by a Sweep or by the id arriving again.
func (k *kernel) remembered(after view, when span) {
	for s, m := range after.marks {
		if was, ok := k.state.marks[s]; ok {
			if was != m {
				k.refuse("%v was remembered until %d and is now until %d", s, was.until, m.until)
			}
			continue
		}
		b, was := k.state.items[s]
		_, still := after.items[s]
		switch {
		case !was || still || !b.claimed || k.settling[settle{claimOf{s, b.token}, acked}] == 0:
			k.refuse("%v was remembered at %q with no ack of it in flight", s, m.key)
		case m.until != b.remember:
			k.refuse("%v was remembered until %d, and was pushed to be remembered until %d", s, m.until, b.remember)
		case m.until <= when.from:
			k.refuse("%v was remembered until %d, which had passed at its ack from %d", s, m.until, when.from)
		default:
			k.moves[moveRemembered]++
		}
	}
	for s, b := range k.state.items {
		_, still := after.items[s]
		_, marked := after.marks[s]
		c := claimOf{s, b.token}
		if !still && !marked && b.claimed && b.remember > when.to &&
			k.settling[settle{c, acked}] > 0 && !landed(s, k.configsOf(s.queue), after) {
			k.refuse("%v was acked and forgotten at once, though it was to be remembered until %d", s, b.remember)
		}
	}
	for s, m := range k.state.marks {
		if _, still := after.marks[s]; still {
			continue
		}
		_, back := after.items[s]
		switch {
		case m.until > when.to:
			k.refuse("%v was forgotten by %d, before its time %d", s, when.to, m.until)
		case !back && k.sweeping[s.queue] == 0:
			k.refuse("%v was forgotten with no Sweep of %q in flight and no push of it", s, s.queue)
		default:
			k.moves[moveForgotten]++
		}
	}
}

func (k *kernel) span() span {
	now := k.clock.now().UnixNano()
	when := span{now, now}
	for r := range k.flight {
		when.from = min(when.from, r.at)
	}
	return when
}

// configsOf is the configs a write on name may have been made under: those of the
// calls in flight on it, or, with none, every config it was opened with.
func (k *kernel) configsOf(name string) []Config {
	var in []Config
	for r := range k.flight {
		if r.cfg.Name == name {
			in = append(in, r.cfg)
		}
	}
	if len(in) == 0 {
		return k.configs[name]
	}
	return in
}

// bound is the largest MaxBytes name is held to, zero when a config leaves it unbounded.
func (k *kernel) bound(name string) int64 {
	var most int64
	for _, cfg := range k.configsOf(name) {
		if cfg.MaxBytes <= 0 {
			return 0
		}
		most = max(most, cfg.MaxBytes)
	}
	return most
}

// read is the store's state under the queues' root, the keys a test planted left out.
func (k *kernel) read(r stateReader) (view, bool) {
	v := newView()
	keys, err := r.Keys("queue/")
	if err != nil {
		k.refuse("the store cannot be listed: %v", err)
		return v, false
	}
	index := map[slot]string{}
	pointers := map[opening]string{}
	for _, key := range keys {
		if k.planted[key] {
			continue
		}
		if raw, ok := r.Get(key); ok {
			k.file(&v, index, pointers, key, raw)
		}
	}

	for o, w := range v.starts {
		if pointers[o] != w.key {
			k.refuse("%v is a start held under %q and pointed at from %q", o, w.key, pointers[o])
		}
		if w.run > v.runs {
			k.refuse("%v is held as run %d, which no start was given", o, w.run)
		}
	}
	for o, key := range pointers {
		if _, ok := v.starts[o]; !ok {
			k.refuse("%v is a start pointed at %q, which holds nothing", o, key)
		}
	}
	for s := range v.items {
		if s.run > v.runs {
			k.refuse("%v is held, and no start was given its run", s)
		}
	}
	for s := range v.marks {
		if s.run > v.runs {
			k.refuse("%v is remembered, and no start was given its run", s)
		}
	}

	for s, it := range v.items {
		if index[s] != it.key {
			k.refuse("%v is held under %q and indexed at %q", s, it.key, index[s])
		}
	}
	for s, m := range v.marks {
		if index[s] != m.key {
			k.refuse("%v is remembered under %q and indexed at %q", s, m.key, index[s])
		}
	}
	for s, key := range index {
		_, item := v.items[s]
		_, marked := v.marks[s]
		if !item && !marked {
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

// file reads one key of the layout the package documents: queue/runs, and
// queue/<name>/{held, index/<item>, ready/<at>/<item>, claimed/<deadline>/<item>,
// done/<forget-at>/<item>, started/<until>/<id>, start/<id>}, where an item is <id>
// or <id>/<run>.
func (k *kernel) file(v *view, index map[slot]string, pointers map[opening]string, key string, raw []byte) {
	if key == "queue/runs" {
		n, err := strconv.ParseUint(string(raw), 10, 64)
		if err != nil || n == 0 {
			k.refuse("%q holds %q, not a run", key, raw)
			return
		}
		v.runs = n
		return
	}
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
	switch n := len(parts); {
	case parts[2] == "held" && n == 3:
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil || n < 0 {
			k.refuse("%q holds %q, not a size", key, raw)
			return
		}
		v.held[name] = n
	case parts[2] == "index" && (n == 4 || n == 5):
		if s, ok := k.slotOf(key, name, parts[3:]); ok {
			index[s] = string(raw)
		}
	case (parts[2] == "ready" || parts[2] == "claimed") && (n == 5 || n == 6):
		k.item(*v, name, parts, key, raw)
	case parts[2] == "done" && (n == 5 || n == 6):
		k.mark(*v, name, parts, key, raw)
	case parts[2] == "started" && n == 5:
		k.window(*v, name, parts, key, raw)
	case parts[2] == "start" && n == 4:
		id, ok := unescaped(parts[3])
		if !ok {
			k.refuse("%q names no id", key)
			return
		}
		pointers[opening{name, id}] = string(raw)
	default:
		k.refuse("%q is not a key of the layout", key)
	}
}

// slotOf reads the item a key's last segments name: an id, then for an item of a
// run its run, twenty digits and never zero.
func (k *kernel) slotOf(key, name string, segs []string) (slot, bool) {
	id, ok := unescaped(segs[0])
	if !ok {
		k.refuse("%q names no id", key)
		return slot{}, false
	}
	s := slot{queue: name, id: id}
	if len(segs) == 2 {
		run, err := strconv.ParseUint(segs[1], 10, 64)
		if len(segs[1]) != 20 || err != nil || run == 0 {
			k.refuse("%q names no run", key)
			return slot{}, false
		}
		s.run = run
	}
	return s, true
}

// mark reads a done key: the item it names, held until its time.
func (k *kernel) mark(v view, name string, parts []string, key string, raw []byte) {
	until, err := strconv.ParseInt(parts[3], 10, 64)
	if len(parts[3]) != 20 || err != nil {
		k.refuse("%q has no time in it", key)
		return
	}
	s, ok := k.slotOf(key, name, parts[4:])
	if !ok {
		return
	}
	if string(raw) != s.id {
		k.refuse("%q remembers %q", key, raw)
	}
	if was, ok := v.marks[s]; ok {
		k.refuse("%v is remembered twice, under %q and %q", s, was.key, key)
	}
	v.marks[s] = mark{key: key, until: until}
}

// window reads a started key: the run a start of its id is, until its time.
func (k *kernel) window(v view, name string, parts []string, key string, raw []byte) {
	until, err := strconv.ParseInt(parts[3], 10, 64)
	if len(parts[3]) != 20 || err != nil {
		k.refuse("%q has no time in it", key)
		return
	}
	id, ok := unescaped(parts[4])
	if !ok {
		k.refuse("%q names no id", key)
		return
	}
	run, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil || run == 0 {
		k.refuse("%q holds %q, not a run", key, raw)
		return
	}
	o := opening{name, id}
	if was, ok := v.starts[o]; ok {
		k.refuse("%v is started twice, under %q and %q", o, was.key, key)
	}
	v.starts[o] = window{key: key, until: until, run: run}
}

func (k *kernel) item(v view, name string, parts []string, key string, raw []byte) {
	at, err := strconv.ParseInt(parts[3], 10, 64)
	if len(parts[3]) != 20 || err != nil {
		k.refuse("%q has no time in it", key)
		return
	}
	s, ok := k.slotOf(key, name, parts[4:])
	if !ok {
		return
	}
	var m queuev1.Record
	if err := m.UnmarshalVT(raw); err != nil {
		k.refuse("%q holds no record: %v", key, err)
		return
	}
	if m.Id != s.id || m.Run != s.run {
		k.refuse("%q holds the record of %q run %d", key, m.Id, m.Run)
	}
	it := stored{key: key, claimed: parts[2] == "claimed", at: at, data: m.Data, attempts: m.Attempts, deadline: m.Deadline, token: m.Token, remember: m.Remember}
	switch {
	case it.claimed && (m.Token == "" || m.Deadline != at):
		k.refuse("%q is claimed until %d with token %q", key, m.Deadline, m.Token)
	case !it.claimed && m.DeliverAt != at:
		k.refuse("%q is ready at %d", key, m.DeliverAt)
	}
	var most uint32
	for _, cfg := range k.configs[name] {
		most = max(most, cfg.MaxAttempts)
	}
	if most > 0 && m.Attempts > most {
		k.refuse("%q was delivered %d times, past its %d attempts", key, m.Attempts, most)
	}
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
	buried := k.fell(s, a, after)
	if buried && a.remember != 0 {
		k.refuse("%v fell into the dead letter to be remembered until %d", s, a.remember)
	}
	switch {
	case buried && a.at >= when.from && a.at <= when.to:
		k.created[s] = k.writes
		k.moves[moveFell]++
		return false
	case k.pushing[pushed{s, string(a.data), a.remember}] > 0:
		if cfgs := k.configsOf(s.queue); !delayed(cfgs, a.at, when) {
			k.refuse("%v was pushed ready at %d, not after its delay of %v from %d to %d", s, a.at, cfgs[0].Delay, when.from, when.to)
			return true
		}
		k.created[s] = k.writes
		k.moves[movePushed]++
		return true
	case s.run != 0 && a.remember == 0 && k.starts(opening{s.queue, s.id}, string(a.data)):
		k.began(s, a, after, when)
		return true
	case buried:
		k.refuse("%v fell into the dead letter ready at %d, not at its burial from %d to %d", s, a.at, when.from, when.to)
	default:
		k.refuse("%v arrived with no push of it in flight and from no queue it is the dead letter of", s)
	}
	return false
}

// starts says whether a Start of o carrying data is in flight.
func (k *kernel) starts(o opening, data string) bool {
	for st := range k.opening {
		if st.at == o && st.data == data {
			return true
		}
	}
	return false
}

// began is the first item of a run a Start made: of the run the counter has just
// given, after the queue's delay, never inside the window of the run before, and with
// a window of its own when the Start holds one past the write.
func (k *kernel) began(s slot, a stored, after view, when span) {
	o := opening{s.queue, s.id}
	cfgs := k.configsOf(s.queue)
	w, windowed := after.starts[o]
	switch was, open := k.state.starts[o]; {
	case after.runs != k.state.runs+1 || s.run != after.runs:
		k.refuse("%v was started as run %d, and the counter went from %d to %d", s, s.run, k.state.runs, after.runs)
	case open && was.until > when.to:
		k.refuse("%v was started inside the window of run %d, open until %d", s, was.run, was.until)
	case k.windowOwed(o, string(a.data), when) && (!windowed || w.run != s.run):
		k.refuse("%v was started with no window for its run, by a Start holding one past the write", s)
	case !delayed(cfgs, a.at, when):
		k.refuse("%v was started ready at %d, not after its delay of %v from %d to %d", s, a.at, cfgs[0].Delay, when.from, when.to)
	default:
		k.created[s] = k.writes
		k.made[o] = k.writes
		k.moves[moveStarted]++
	}
}

// opened checks the starts one write left, and the run counter: the counter only
// grows, and by one only beside a run started; a window comes only from a Start in
// flight, at its time, holding the run started beside it, and replaces one only
// once that one has closed; a window goes only once closed, by a Sweep or a Start.
func (k *kernel) opened(after view, when span) {
	if after.runs < k.state.runs {
		k.refuse("the run counter went back from %d to %d", k.state.runs, after.runs)
	}
	if after.runs > k.state.runs {
		started := 0
		for s := range after.items {
			if _, was := k.state.items[s]; !was && s.run == after.runs {
				started++
			}
		}
		if started != 1 {
			k.refuse("the run counter went from %d to %d, and %d items of run %d arrived", k.state.runs, after.runs, started, after.runs)
		}
	}
	for o, w := range after.starts {
		was, open := k.state.starts[o]
		if open && was == w {
			continue
		}
		switch {
		case !k.startsUntil(o, w.until):
			k.refuse("%v was given the window %q with no Start of it until %d in flight", o, w.key, w.until)
		case w.run != after.runs || after.runs != k.state.runs+1:
			k.refuse("%v was given a window for run %d, and no run of it was started then", o, w.run)
		case w.until <= when.from:
			k.refuse("%v was given a window closed at %d, before the start from %d", o, w.until, when.from)
		case open && was.until > when.to:
			k.refuse("%v had its window until %d replaced before it closed", o, was.until)
		}
	}
	for o, w := range k.state.starts {
		if _, still := after.starts[o]; still {
			continue
		}
		switch {
		case w.until > when.to:
			k.refuse("%v had its window closed by %d, before its time %d", o, when.to, w.until)
		case k.sweeping[o.queue] == 0 && !k.startsAny(o):
			k.refuse("%v had its window closed with no Sweep of %q or Start of it in flight", o, o.queue)
		default:
			k.moves[moveClosed]++
		}
	}
}

// windowOwed says whether every Start of o carrying data in flight holds a window past
// the write at when, so the run one of them started must leave one.
func (k *kernel) windowOwed(o opening, data string, when span) bool {
	for st := range k.opening {
		if st.at == o && st.data == data && st.until <= when.to {
			return false
		}
	}
	return true
}

// startsUntil says whether a Start of o holding its window until until is in flight.
func (k *kernel) startsUntil(o opening, until int64) bool {
	for st := range k.opening {
		if st.at == o && st.until == until {
			return true
		}
	}
	return false
}

// startsAny says whether any Start of o is in flight.
func (k *kernel) startsAny(o opening) bool {
	for st := range k.opening {
		if st.at == o {
			return true
		}
	}
	return false
}

// fell says whether a queue whose dead letter s's queue is let s's item go in the
// write, with a's payload.
func (k *kernel) fell(s slot, a stored, after view) bool {
	for name, cfgs := range k.configs {
		from := slot{name, s.id, s.run}
		was, held := k.state.items[from]
		_, still := after.items[from]
		if !held || still || !bytes.Equal(was.data, a.data) {
			continue
		}
		for _, cfg := range cfgs {
			if cfg.DeadLetter == s.queue {
				return true
			}
		}
	}
	return false
}

func delayed(cfgs []Config, at int64, when span) bool {
	for _, cfg := range cfgs {
		if at >= later(when.from, cfg.Delay) && at <= later(when.to, cfg.Delay) {
			return true
		}
	}
	return false
}

// landed says whether the dead letter of one of cfgs holds s's id after the write,
// as an item or as an id it still remembers.
func landed(s slot, cfgs []Config, after view) bool {
	for _, cfg := range cfgs {
		dead := slot{cfg.DeadLetter, s.id, s.run}
		_, item := after.items[dead]
		_, marked := after.marks[dead]
		if item || marked {
			return true
		}
	}
	return false
}

// leave is an item the write took out of its queue.
func (k *kernel) leave(s slot, b stored, after view, now int64) {
	cfgs := k.configsOf(s.queue)
	if len(cfgs) == 0 {
		k.refuse("%v left queue %q, which nobody opened", s, s.queue)
		return
	}
	if b.claimed {
		k.settled(s, b, cfgs, after, now)
		return
	}
	switch {
	case k.removing[s] > 0:
		k.removed[s] = k.writes
		k.moves[moveRemoved]++
	case k.expires(s.queue, b, now):
		k.dropped[s.queue]++
		k.moves[moveExpired]++
	case landed(s, cfgs, after) && k.retires(s.queue, b, now):
		k.retired[s.queue]++
		k.moves[moveRetired]++
	case len(k.expiring[s.queue]) > 0:
		k.refuse("%v left ready within the budget of every Expire on %q in flight", s, s.queue)
	default:
		k.refuse("%v left ready with no Remove, Expire or Retire in flight that could take it", s)
	}
}

// settled is a claimed item that left: acked, or buried with its attempts spent.
func (k *kernel) settled(s slot, b stored, cfgs []Config, after view, now int64) {
	c := claimOf{s, b.token}
	over := b.deadline <= now || k.settling[settle{c, failed}] > 0
	var how ending
	if k.settling[settle{c, acked}] > 0 {
		how = acked
	}
	var spent []Config
	for _, cfg := range cfgs {
		if over && b.attempts >= cfg.MaxAttempts {
			spent = append(spent, cfg)
		}
	}
	if landed(s, spent, after) {
		how |= failed
	}
	switch {
	case how&acked != 0:
		k.ended[c] |= how
		k.moves[moveAcked]++
	case how != 0:
		k.ended[c] |= how
		k.moves[moveBuried]++
	case len(spent) > 0:
		k.refuse("%v spent its %d attempts and is not in the dead letter %q", s, spent[0].MaxAttempts, spent[0].DeadLetter)
	default:
		k.refuse("%v left its claim %q unacknowledged, with %d of %d attempts made and its deadline %d ahead", s, b.token, b.attempts, cfgs[0].MaxAttempts, b.deadline)
	}
}

// expires says whether an Expire in flight may drop b. A size budget is judged
// against the state before the write only when the Expire ran alone.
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
	runs := k.claiming[s.queue]
	cfgs := k.configsOf(s.queue)
	switch {
	case len(runs) == 0:
		k.refuse("%v was claimed with no Claim on %q in flight", s, s.queue)
	case b.at > when.to:
		k.refuse("%v was claimed at %d, before it was due at %d", s, when.to, b.at)
	case a.attempts != b.attempts+1:
		k.refuse("%v was claimed from attempt %d to %d", s, b.attempts, a.attempts)
	case a.deadline <= when.from:
		k.refuse("%v was claimed at %d until %d, which is past", s, when.from, a.deadline)
	case !visible(cfgs, a.deadline, when):
		k.refuse("%v was claimed until %d, not the visibility timeout %v after its claim from %d to %d", s, a.deadline, cfgs[0].VisibilityTimeout, when.from, when.to)
	case !bytes.Equal(a.data, b.data) || a.remember != b.remember:
		k.refuse("%v was claimed with a payload or a time to be remembered it was not pushed with", s)
	case k.handed[claimOf{s, a.token}] != nil:
		k.refuse("%v was claimed under token %q, which was handed out before", s, a.token)
	default:
		if len(runs) == 1 && !runs[0].shared {
			k.longest(s, b)
		}
		k.handed[claimOf{s, a.token}] = &handed{data: a.data, attempt: a.attempts, deadline: a.deadline}
		k.moves[moveClaimed]++
	}
}

func visible(cfgs []Config, deadline int64, when span) bool {
	for _, cfg := range cfgs {
		if deadline >= later(when.from, cfg.VisibilityTimeout) && deadline <= later(when.to, cfg.VisibilityTimeout) {
			return true
		}
	}
	return false
}

// longest refuses a claim of b while another ready item of its queue had been due
// longer. Items due at one time may go in any order.
func (k *kernel) longest(s slot, b stored) {
	for o, it := range k.state.items {
		if o.queue == s.queue && !it.claimed && it.at < b.at {
			k.refuse("%v was claimed while %v had been due longer, since %d against %d", s, o, it.at, b.at)
			return
		}
	}
}

// giveBack is a claimed item the write made ready again.
func (k *kernel) giveBack(s slot, b, a stored, when span) {
	cfgs := k.configsOf(s.queue)
	c := claimOf{s, b.token}
	expired := b.deadline <= when.to
	nacked := k.settling[settle{c, failed}] > 0
	var live, timed bool
	for _, cfg := range cfgs {
		if b.attempts >= cfg.MaxAttempts {
			continue
		}
		live = true
		wait := retryWait(cfg, b.attempts)
		timed = timed || expired && retried(a.at, span{b.deadline, b.deadline}, wait) || nacked && retried(a.at, when, wait)
	}
	switch {
	case len(cfgs) == 0:
		k.refuse("%v came back in queue %q, which nobody opened", s, s.queue)
	case !expired && !nacked:
		k.refuse("%v was taken from its claim %q before its deadline %d, with no Nack of it", s, b.token, b.deadline)
	case !live:
		k.refuse("%v spent its %d attempts and came back ready instead of going to the dead letter", s, cfgs[0].MaxAttempts)
	case a.attempts != b.attempts || !bytes.Equal(a.data, b.data) || a.remember != b.remember:
		k.refuse("%v came back changed", s)
	case !timed:
		k.refuse("%v came back ready at %d, not %v after its claim until %d failed", s, a.at, time.Duration(retryWait(cfgs[0], b.attempts)), b.deadline)
	default:
		k.ended[c] |= failed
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

func (k *kernel) begin(cfg Config) call {
	r := &running{cfg: cfg, at: k.clock.now().UnixNano(), shared: len(k.flight) > 0}
	for o := range k.flight {
		o.shared = true
	}
	k.flight[r] = true
	return call{queue: cfg.Name, start: k.writes, run: r}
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
	if !slices.ContainsFunc(k.configs[want.Name], func(c Config) bool { return agrees(c, want) }) {
		k.configs[want.Name] = append(k.configs[want.Name], want)
	}
	return &watched{Queue: q, k: k, declared: want}
}

// pushCall is a push in flight, with which of its ids the queue held as it began.
type pushCall struct {
	call
	items []pushed
	held  map[slot]bool
}

func (k *kernel) beforePush(cfg Config, items []Item) pushCall {
	k.mu.Lock()
	defer k.mu.Unlock()
	c := pushCall{call: k.begin(cfg), held: map[slot]bool{}}
	for _, item := range items {
		var remember int64
		if !item.Remember.IsZero() {
			remember = item.Remember.UnixNano()
		}
		p := pushed{slot{cfg.Name, item.ID, item.Run}, string(item.Data), remember}
		c.items = append(c.items, p)
		k.pushing[p]++
		_, c.held[p.slot] = k.state.items[p.slot]
		if m, ok := k.state.marks[p.slot]; ok && m.until > c.run.at {
			c.held[p.slot] = true
		}
	}
	return c
}

// afterPush holds a push that succeeded to each id having been held as it began or
// having arrived since, by any push or burial.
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

func (k *kernel) beforeClaim(cfg Config) call {
	k.mu.Lock()
	defer k.mu.Unlock()
	c := k.begin(cfg)
	k.claiming[cfg.Name] = append(k.claiming[cfg.Name], c.run)
	return c
}

func (k *kernel) afterClaim(c call, d Delivery, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	alone := k.end(c)
	k.claiming[c.queue] = without(k.claiming[c.queue], c.run)
	switch {
	case err == nil:
		s := slot{c.queue, d.ID, d.Run}
		h := k.handed[claimOf{s, d.Token}]
		switch {
		case h == nil:
			k.refuse("Claim on %q answered %q under token %q, which no write claimed", c.queue, d.ID, d.Token)
		case h.answered:
			k.refuse("Claim on %q answered token %q twice", c.queue, d.Token)
		case !bytes.Equal(h.data, d.Data) || h.attempt != d.Attempt || h.deadline != d.Deadline.UnixNano():
			k.refuse("Claim on %q answered %q attempt %d until %d, and the store claimed %v attempt %d until %d",
				c.queue, d.ID, d.Attempt, d.Deadline.UnixNano(), s, h.attempt, h.deadline)
		case !k.covers(c.queue, d):
			k.refuse("Claim on %q answered %q attempt %d with the horizon %d, which a redelivery can outlast",
				c.queue, d.ID, d.Attempt, d.Horizon.UnixNano())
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

// covers says whether d's horizon is at or past the end of every redelivery one of
// its queue's configs allows: after each attempt left fails at its deadline, the
// retry wait Config documents and a visibility timeout.
func (k *kernel) covers(name string, d Delivery) bool {
	for _, cfg := range k.configsOf(name) {
		end := float64(d.Deadline.UnixNano())
		for n := d.Attempt; n < cfg.MaxAttempts && end < math.MaxInt64; n++ {
			end += retryWait(cfg, n) + float64(cfg.VisibilityTimeout)
		}
		if float64(d.Horizon.UnixNano()) >= math.Min(end, math.MaxInt64)-4e3 {
			return true
		}
	}
	return false
}

func (k *kernel) beforeSettle(cfg Config, d Delivery, how ending) call {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.settling[settle{claimOf{slot{cfg.Name, d.ID, d.Run}, d.Token}, how}]++
	return k.begin(cfg)
}

func (k *kernel) afterSettle(c call, d Delivery, how ending, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.end(c)
	claim := claimOf{slot{c.queue, d.ID, d.Run}, d.Token}
	key := settle{claim, how}
	if k.settling[key]--; k.settling[key] == 0 {
		delete(k.settling, key)
	}
	if err == nil && k.ended[claim]&how == 0 {
		k.refuse("settling %q's claim %q on %q succeeded, and the claim did not end by it", d.ID, d.Token, c.queue)
	}
}

func (k *kernel) beforeRemove(cfg Config, id string) call {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.removing[slot{cfg.Name, id, 0}]++
	return k.begin(cfg)
}

func (k *kernel) afterRemove(c call, id string, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.end(c)
	s := slot{c.queue, id, 0}
	if k.removing[s]--; k.removing[s] == 0 {
		delete(k.removing, s)
	}
	if err == nil && k.removed[s] <= c.start {
		k.refuse("Remove of %v succeeded, and the item did not leave", s)
	}
}

func (k *kernel) beforeSweep(cfg Config) call {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.sweeping[cfg.Name]++
	return k.begin(cfg)
}

func (k *kernel) afterSweep(c call, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.sweeping[c.queue]--; k.sweeping[c.queue] == 0 {
		delete(k.sweeping, c.queue)
	}
	if !k.end(c) || err != nil {
		return
	}
	for s, it := range k.state.items {
		if s.queue == c.queue && it.claimed && it.deadline <= c.run.at {
			k.refuse("Sweep of %q succeeded, and %v is still claimed past its deadline %d", c.queue, s, it.deadline)
		}
	}
	for s, m := range k.state.marks {
		if s.queue == c.queue && m.until <= c.run.at {
			k.refuse("Sweep of %q succeeded, and %v is still remembered past its time %d", c.queue, s, m.until)
		}
	}
	for o, w := range k.state.starts {
		if o.queue == c.queue && w.until <= c.run.at {
			k.refuse("Sweep of %q succeeded, and %v still holds its window past its time %d", c.queue, o, w.until)
		}
	}
}

// startCall is a Start in flight, with the window its id held as it began.
type startCall struct {
	call
	st   starting
	open bool
}

func (k *kernel) beforeStart(cfg Config, id string, data []byte, until time.Time) startCall {
	k.mu.Lock()
	defer k.mu.Unlock()
	var at int64
	if !until.IsZero() {
		at = until.UnixNano()
	}
	c := startCall{call: k.begin(cfg), st: starting{opening{cfg.Name, id}, string(data), at}}
	k.opening[c.st]++
	w, open := k.state.starts[c.st.at]
	c.open = open && w.until > c.run.at
	return c
}

// afterStart holds a Start that succeeded to its id's window having been open as it
// began, or to a run of it having been started since.
func (k *kernel) afterStart(c startCall, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.end(c.call)
	if k.opening[c.st]--; k.opening[c.st] == 0 {
		delete(k.opening, c.st)
	}
	if err != nil {
		return
	}
	switch {
	case k.made[c.st.at] > c.start:
	case c.open:
		k.moves[moveRepeat]++
	default:
		k.refuse("Start of %v succeeded, and the queue neither held a window for it nor started a run", c.st.at)
	}
}

// passCall is an Expire or a Retire in flight, with what its queue had lost that way
// as it began.
type passCall struct {
	call
	before int
}

func (k *kernel) beforeExpire(cfg Config, age time.Duration, size int64) passCall {
	k.mu.Lock()
	defer k.mu.Unlock()
	c := passCall{call: k.begin(cfg), before: k.dropped[cfg.Name]}
	k.expiring[cfg.Name] = append(k.expiring[cfg.Name], budget{age, size, c.run})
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

func (k *kernel) beforeRetire(cfg Config, age time.Duration) passCall {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.retiring[cfg.Name] = append(k.retiring[cfg.Name], age)
	return passCall{call: k.begin(cfg), before: k.retired[cfg.Name]}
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

func (w *watched) Push(id string, data []byte) error {
	return w.PushWith([]Item{{ID: id, Data: data}})
}

func (w *watched) PushWith(items []Item, also ...raft.BatchOp) error {
	c := w.k.beforePush(w.declared, items)
	err := w.Queue.PushWith(items, also...)
	w.k.afterPush(c, err)
	return err
}

func (w *watched) Start(id string, data []byte, until time.Time) error {
	c := w.k.beforeStart(w.declared, id, data, until)
	err := w.Queue.Start(id, data, until)
	w.k.afterStart(c, err)
	return err
}

func (w *watched) Claim() (Delivery, error) {
	c := w.k.beforeClaim(w.declared)
	d, err := w.Queue.Claim()
	w.k.afterClaim(c, d, err)
	return d, err
}

func (w *watched) Ack(d Delivery) error {
	c := w.k.beforeSettle(w.declared, d, acked)
	err := w.Queue.Ack(d)
	w.k.afterSettle(c, d, acked, err)
	return err
}

func (w *watched) Nack(d Delivery) error {
	c := w.k.beforeSettle(w.declared, d, failed)
	err := w.Queue.Nack(d)
	w.k.afterSettle(c, d, failed, err)
	return err
}

func (w *watched) Remove(id string) error {
	c := w.k.beforeRemove(w.declared, id)
	err := w.Queue.Remove(id)
	w.k.afterRemove(c, id, err)
	return err
}

func (w *watched) Sweep() error {
	c := w.k.beforeSweep(w.declared)
	err := w.Queue.Sweep()
	w.k.afterSweep(c, err)
	return err
}

func (w *watched) Expire(age time.Duration, size int64) (int, error) {
	c := w.k.beforeExpire(w.declared, age, size)
	n, err := w.Queue.Expire(age, size)
	w.k.afterExpire(c, age, size, n, err)
	return n, err
}

func (w *watched) Retire(age time.Duration) (int, error) {
	c := w.k.beforeRetire(w.declared, age)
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
