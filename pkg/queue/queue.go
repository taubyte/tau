package queue

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/taubyte/tau/pkg/raft"
)

// Delivery is one handing-out of one item. Token identifies THIS delivery: an
// Ack or Nack carrying a token the queue no longer holds is refused with
// [ErrStaleDelivery], so a consumer whose claim expired cannot acknowledge work
// that has since been given to somebody else.
type Delivery struct {
	// ID is the item's id, as pushed.
	ID string
	// Run is the run the item is part of, as pushed or as [Queue.Start] numbered it.
	// Zero is no run. A consumer handing the item on pushes it with the id.
	Run uint64
	// Data is the payload, as pushed.
	Data []byte
	// Attempt is which delivery this is, counting from one.
	Attempt uint32
	// Deadline is when this claim expires and the item becomes deliverable
	// again.
	Deadline time.Time
	// Token identifies this delivery. It is opaque.
	Token string
	// Horizon is the latest this item can still be out with a consumer if every
	// attempt it has left fails: Deadline, then for each attempt left the longest
	// retry delay it can wait and a visibility timeout. A consumer that hands the
	// item's id on to another queue passes it as that push's [Item.Remember]. It
	// holds while the queue keeps up: expiry is lazy, and an item due behind a
	// backlog is claimed later than this, as it is under a budget redeployed larger.
	Horizon time.Time
}

// Option adjusts a group at construction.
type Option func(*Group) error

// WithClock replaces the source of time every decision here is made against.
func WithClock(now func() time.Time) Option {
	return func(g *Group) error {
		if now == nil {
			return ErrNoClock
		}
		g.now = now
		return nil
	}
}

// Group is the set of queues over one store; a queue is opened from a group, never
// built on its own. Every queue it opens takes the same lock, so two Queue values for
// one name exclude each other, and the lock covers the move into the dead letter.
// Queues over one store never wrote concurrently anyway: their writes are entries in
// one log. The lock is held across a store call so the read it decided on cannot go
// stale before the write lands.
type Group struct {
	store Store
	now   func() time.Time

	mu sync.Mutex
}

// NewGroup builds a group over store. It reads nothing and writes nothing.
func NewGroup(store Store, opts ...Option) (*Group, error) {
	if store == nil {
		return nil, ErrNoStore
	}
	g := &Group{store: &settling{Store: store}, now: time.Now}
	for _, opt := range opts {
		if err := opt(g); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// Open returns the queue cfg describes. Opening the same name twice is
// harmless: the two values share the group's lock, so they are one writer.
func (g *Group) Open(cfg Config) (*Queue, error) {
	effective, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	return &Queue{
		group: g,
		cfg:   effective,
		keys:  newKeyspace(effective.Name),
		dead:  newKeyspace(effective.DeadLetter),
	}, nil
}

// Queue is a replicated work queue. See the package documentation for the state
// machine.
type Queue struct {
	group *Group
	cfg   Config
	keys  keyspace
	dead  keyspace
}

// Config returns the configuration in force, with defaults filled in. Its
// DeadLetter field names the queue exhausted items move to; open that name on
// the same group to drain it.
func (q *Queue) Config() Config { return q.cfg }

// Item is one thing to push: the pair [Queue.Push] takes, for the form that
// takes several.
type Item struct {
	ID   string
	Data []byte

	// Run is the run the item is part of: with the id, it names the item. Zero is
	// no run. A consumer handing on an item it was delivered sets it to that
	// delivery's [Delivery.Run], so another run of the same id is another item
	// here, and is held, remembered and forgotten apart from this one.
	Run uint64

	// Remember is when the queue may forget the item once it is acked. Until then
	// the queue still holds it, so a push of its id and run is a no-op. A consumer
	// handing on an item it was delivered sets it to that delivery's
	// [Delivery.Horizon], and a little later for a push still on its way: the
	// item coming back after this one was acked then cannot start the work here
	// again. Zero forgets the item at the ack.
	Remember time.Time
}

// Push adds an item of no run. An item the queue holds — waiting, claimed, backing
// off, or acked and still remembered (see [Item.Remember]) — is a no-op, so a
// producer that cannot tell whether its last push landed may repeat it. An item
// that was acked and is no longer remembered is gone, and pushing its id again is a
// new item; Push itself remembers nothing past the ack.
func (q *Queue) Push(id string, data []byte) error {
	return q.PushWith([]Item{{ID: id, Data: data}})
}

// PushWith adds items and applies the caller's own operations in the same
// replicated entry, so a producer gets both or neither. It is for a key outside this
// queue that means "the push happened": a clock claiming a period must not record the
// claim without the work.
//
// The operations may not touch this queue, its dead letter, the group's run counter
// or queue/settled ([ErrReservedKey]). Otherwise it is [Queue.Push] for items of any run: an
// item already held is skipped, and no items still commits the operations.
func (q *Queue) PushWith(items []Item, also ...raft.BatchOp) error {
	for _, item := range items {
		if item.ID == "" {
			return ErrEmptyID
		}
	}
	for _, op := range also {
		key, err := touched(op)
		if err != nil {
			return err
		}
		if q.owns(key) {
			return fmt.Errorf("%w: %q", ErrReservedKey, key)
		}
	}

	q.group.mu.Lock()
	defer q.group.mu.Unlock()

	if err := q.prepare(); err != nil {
		return err
	}

	ops := append([]raft.BatchOp(nil), also...)
	now := q.group.now()
	seen := make(map[identity]bool, len(items))
	var added int64
	for _, item := range items {
		// An item twice in one call is one item. The index read below sees committed
		// state only, so without this one item would land under two ready keys and
		// become unclaimable.
		if seen[identity{item.ID, item.Run}] {
			continue
		}
		seen[identity{item.ID, item.Run}] = true
		adding, err := q.adding(item, now)
		if err != nil {
			return err
		}
		ops = append(ops, adding...)
		if len(adding) > 0 {
			added += int64(len(item.Data))
		}
	}
	return q.commit(ops, added)
}

// identity is an item's identity in a queue: its id and its run.
type identity struct {
	id  string
	run uint64
}

// adding is the writes that add item, ready after the queue's delay from now, or
// none when the queue holds it.
func (q *Queue) adding(item Item, now time.Time) ([]raft.BatchOp, error) {
	held, lapsed := q.holds(q.keys, item.ID, item.Run, now)
	if held {
		return nil, nil
	}
	var ops []raft.BatchOp
	if lapsed != "" {
		ops = append(ops, del(lapsed))
	}
	at := addClamped(now, q.cfg.Delay)
	value, err := record{ID: item.ID, Run: item.Run, Data: item.Data, DeliverAt: at.UnixNano(), Remember: unixNanos(item.Remember)}.encode()
	if err != nil {
		return nil, err
	}
	key := q.keys.ready(at, item.ID, item.Run)
	return append(ops, set(key, value), set(q.keys.index(item.ID, item.Run), []byte(key))), nil
}

// commit writes ops as one entry, with the bytes the queue holds grown by added,
// refusing the lot past MaxBytes.
func (q *Queue) commit(ops []raft.BatchOp, added int64) error {
	if len(ops) == 0 {
		return nil
	}
	if added > 0 {
		held := q.heldBy(q.keys)
		if q.cfg.MaxBytes > 0 && held+added > q.cfg.MaxBytes {
			return fmt.Errorf("%w: it holds %d of %d bytes and this push is %d", ErrFull, held, q.cfg.MaxBytes, added)
		}
		ops = append(ops, q.holding(q.keys, held+added))
	}
	return q.group.store.Batch(ops, q.cfg.ApplyTimeout)
}

// heldBy is the bytes the queue under k holds.
func (q *Queue) heldBy(k keyspace) int64 {
	raw, ok := q.group.store.Get(k.held())
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// holding is the write that says the queue under k holds n bytes.
func (q *Queue) holding(k keyspace, n int64) raft.BatchOp {
	return set(k.held(), []byte(strconv.FormatInt(max(n, 0), 10)))
}

// Held is the bytes this queue's items hold, ready and claimed together.
func (q *Queue) Held() int64 {
	q.group.mu.Lock()
	defer q.group.mu.Unlock()
	return q.heldBy(q.keys)
}

// holds says whether the queue under k holds the item of id and run at now: waiting
// or claimed, or acked and still remembered. A mark whose time has come holds
// nothing, and its key is returned for the write that takes the item again to drop.
// An index naming a key the queue cannot read holds the item, as it always has.
func (q *Queue) holds(k keyspace, id string, run uint64, now time.Time) (held bool, lapsed string) {
	raw, exists := q.group.store.Get(k.index(id, run))
	if !exists {
		return false, ""
	}
	key := string(raw)
	if !strings.HasPrefix(key, k.donePrefix()) {
		return true, ""
	}
	mark, err := k.parse(key)
	if err != nil || mark.at.After(now) {
		return true, ""
	}
	return false, key
}

// owns is whether a key is part of this queue's state machine, its dead letter's, the
// group's run counter, or the key a barrier settles with.
func (q *Queue) owns(key string) bool {
	return strings.HasPrefix(key, q.keys.prefix) || strings.HasPrefix(key, q.dead.prefix) ||
		key == runsKey || key == settledKey
}

// touched is the key one operation acts on, refusing one that names neither
// side or both — which a caller assembling a raft.BatchOp by hand can write and
// which the store would apply as something nobody meant.
func touched(op raft.BatchOp) (string, error) {
	switch {
	case op.Set != nil && op.Delete == nil:
		return op.Set.Key, nil
	case op.Delete != nil && op.Set == nil:
		return op.Delete.Key, nil
	}
	return "", ErrMalformedOp
}

// Remove withdraws an item of no run nobody has claimed: Push's counterpart. Ready,
// delayed and backing off are all deleted, and the id is pushable again.
//
// A claimed item is refused with [ErrClaimed]: deleting it would let the id be
// claimed twice. [ErrNotFound] for an id the queue does not hold, so a producer may
// repeat a withdrawal.
func (q *Queue) Remove(id string) error {
	q.group.mu.Lock()
	defer q.group.mu.Unlock()

	if err := q.prepare(); err != nil {
		return err
	}

	raw, exists := q.group.store.Get(q.keys.index(id, 0))
	if !exists {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	key := string(raw)
	state, err := q.keys.parse(key)
	if err != nil {
		return err
	}
	switch state.state {
	case claimedSegment:
		return fmt.Errorf("%w: %q", ErrClaimed, id)
	case doneSegment:
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	rec, err := q.load(key)
	if err != nil {
		return err
	}

	return q.group.store.Batch([]raft.BatchOp{
		del(key),
		del(q.keys.index(id, 0)),
		q.holding(q.keys, q.heldBy(q.keys)-int64(len(rec.Data))),
	}, q.cfg.ApplyTimeout)
}

// Claim hands out the item that has been deliverable longest, and makes it
// invisible until its deadline. It returns [ErrNoItem] when nothing is deliverable
// and [ErrNotLeader] on a follower.
//
// It first moves every expired claim back to ready after its retry delay, or to the
// dead letter if its attempts are spent.
func (q *Queue) Claim() (Delivery, error) {
	q.group.mu.Lock()
	defer q.group.mu.Unlock()

	if err := q.prepare(); err != nil {
		return Delivery{}, err
	}
	now := q.group.now()
	if err := q.repair(now); err != nil {
		return Delivery{}, err
	}

	keys, err := q.sorted(q.keys.readyPrefix())
	if err != nil {
		return Delivery{}, err
	}
	if len(keys) == 0 {
		return Delivery{}, ErrNoItem
	}

	// Ready keys sort by the time they become deliverable, so the first one is
	// the next item due and nothing after it can be due earlier.
	key := keys[0]
	due, err := q.keys.parse(key)
	if err != nil {
		return Delivery{}, err
	}
	if due.at.After(now) {
		return Delivery{}, ErrNoItem
	}
	rec, err := q.load(key)
	if err != nil {
		return Delivery{}, err
	}

	deadline := addClamped(now, q.cfg.VisibilityTimeout)
	rec.Attempts++
	rec.Deadline = deadline.UnixNano()
	rec.Token = newToken(now)
	value, err := rec.encode()
	if err != nil {
		return Delivery{}, err
	}

	claimed := q.keys.claimed(deadline, rec.ID, rec.Run)
	if err := q.group.store.Batch([]raft.BatchOp{
		del(key),
		set(claimed, value),
		set(q.keys.index(rec.ID, rec.Run), []byte(claimed)),
	}, q.cfg.ApplyTimeout); err != nil {
		return Delivery{}, err
	}

	return Delivery{
		ID:       rec.ID,
		Run:      rec.Run,
		Data:     rec.Data,
		Attempt:  rec.Attempts,
		Deadline: deadline,
		Token:    rec.Token,
		Horizon:  horizon(q.cfg, rec.Attempts, deadline),
	}, nil
}

// Ack removes a claimed item for good. It succeeds after the deadline as long as the
// item has not been redelivered, since the late consumer still did the work; once
// somebody else claims it, the ack is [ErrStaleDelivery].
//
// An item pushed with a [Item.Remember] still in the future leaves its id and run
// behind, in the same entry, until then: the queue holds it as a done mark, a push of
// that id and run is a no-op, and [Queue.Sweep] drops it once its time has come.
func (q *Queue) Ack(d Delivery) error {
	q.group.mu.Lock()
	defer q.group.mu.Unlock()

	if err := q.prepare(); err != nil {
		return err
	}
	key, rec, err := q.held(d)
	if err != nil {
		return err
	}

	ops := []raft.BatchOp{del(key)}
	if forget := time.Unix(0, rec.Remember); rec.Remember > 0 && forget.After(q.group.now()) {
		mark := q.keys.done(forget, rec.ID, rec.Run)
		ops = append(ops, set(mark, []byte(rec.ID)), set(q.keys.index(rec.ID, rec.Run), []byte(mark)))
	} else {
		ops = append(ops, del(q.keys.index(rec.ID, rec.Run)))
	}
	ops = append(ops, q.holding(q.keys, q.heldBy(q.keys)-int64(len(rec.Data))))
	return q.group.store.Batch(ops, q.cfg.ApplyTimeout)
}

// Nack gives an item back now rather than waiting out the visibility timeout. It
// counts as a failed delivery: the item comes back after the retry delay for the
// attempt that just failed, or moves to the dead-letter queue if that attempt was
// its last.
func (q *Queue) Nack(d Delivery) error {
	q.group.mu.Lock()
	defer q.group.mu.Unlock()

	if err := q.prepare(); err != nil {
		return err
	}
	key, rec, err := q.held(d)
	if err != nil {
		return err
	}
	now := q.group.now()
	return q.fail(key, rec, now, now)
}

// Sweep advances every expired claim without claiming anything: it is the pass
// Claim runs first, exposed on its own. A queue nobody is claiming from still
// needs it, because that is when an exhausted item reaches the dead letter. It
// also forgets every acked item whose time to be remembered has come, and every
// start whose window has closed, which Claim leaves alone: a push or a start
// already treats such an entry as gone.
func (q *Queue) Sweep() error {
	q.group.mu.Lock()
	defer q.group.mu.Unlock()

	if err := q.prepare(); err != nil {
		return err
	}
	now := q.group.now()
	if err := q.repair(now); err != nil {
		return err
	}
	if err := q.forget(doneSegment, indexSegment, now); err != nil {
		return err
	}
	return q.forget(startedSegment, startSegment, now)
}

// forgetPerEntry bounds how many keys one entry drops, so a sweep after a long gap
// writes several modest entries rather than one that holds them all.
const forgetPerEntry = 256

// forget drops every key under the timed segment whose time has come, done marks or
// started windows, with the key under the pointing segment that names it while that
// still does. The keys sort by that time, so the scan stops at the first one still in
// the future. Each entry drops a share; one that fails leaves the rest for the next
// sweep.
func (q *Queue) forget(timed, pointing string, now time.Time) error {
	keys, err := q.sorted(q.keys.under(timed))
	if err != nil {
		return err
	}
	var ops []raft.BatchOp
	for i, key := range keys {
		parsed, err := q.keys.parse(key)
		if err != nil {
			return err
		}
		if parsed.at.After(now) {
			break
		}
		ops = append(ops, del(key))
		at := q.keys.pointer(pointing, parsed.name)
		if named, ok := q.group.store.Get(at); ok && string(named) == key {
			ops = append(ops, del(at))
		}
		if (i+1)%forgetPerEntry == 0 {
			if err := q.group.store.Batch(ops, q.cfg.ApplyTimeout); err != nil {
				return err
			}
			ops = nil
		}
	}
	if len(ops) == 0 {
		return nil
	}
	return q.group.store.Batch(ops, q.cfg.ApplyTimeout)
}

// Depth reports how many items are waiting — including ones whose delay or
// backoff has not elapsed — and how many are claimed. It reads local state
// without a barrier, so on a follower it can lag; it is for observability, not
// for decisions.
func (q *Queue) Depth() (ready, claimed int, err error) {
	readyKeys, err := q.group.store.Keys(q.keys.readyPrefix())
	if err != nil {
		return 0, 0, err
	}
	claimedKeys, err := q.group.store.Keys(q.keys.claimedPrefix())
	return len(readyKeys), len(claimedKeys), err
}

// prepare refuses a write on a follower, then barriers so a fresh leader does not
// read a stale ready set and hand out an item its predecessor claimed. The store's
// Batch is the real authority on leadership; the check saves a useless scan.
func (q *Queue) prepare() error {
	if !q.group.store.IsLeader() {
		return ErrNotLeader
	}
	return q.group.store.Barrier(q.cfg.ApplyTimeout)
}

// repair moves every claim whose deadline has passed. Claimed keys sort by
// deadline, so it stops at the first one still in the future and does work
// proportional to what expired rather than to the depth of the queue.
func (q *Queue) repair(now time.Time) error {
	claimed, err := q.sorted(q.keys.claimedPrefix())
	if err != nil {
		return err
	}
	for _, key := range claimed {
		claim, err := q.keys.parse(key)
		if err != nil {
			return err
		}
		if claim.at.After(now) {
			return nil
		}
		rec, err := q.load(key)
		if err != nil {
			return err
		}
		// fail writes to the ready or dead-letter prefix, never back into the
		// claimed one, so the listing above stays valid as it goes.
		if err := q.fail(key, rec, claim.at, now); err != nil {
			return err
		}
	}
	return nil
}

// fail takes an item off the claimed side after a delivery did not succeed:
// back to ready after the retry delay, or to the dead letter once the attempts
// are spent. failedAt is when the delivery failed — a claim's deadline, or now
// for a nack — so a late sweep does not stretch the backoff.
func (q *Queue) fail(key string, rec record, failedAt, now time.Time) error {
	if rec.Attempts >= q.cfg.MaxAttempts {
		return q.bury(key, rec, now)
	}

	at := addClamped(failedAt, backoff(q.cfg, rec.Attempts))
	rec.DeliverAt = at.UnixNano()
	rec.Deadline = 0
	rec.Token = ""
	value, err := rec.encode()
	if err != nil {
		return err
	}

	ready := q.keys.ready(at, rec.ID, rec.Run)
	return q.group.store.Batch([]raft.BatchOp{
		del(key),
		set(ready, value),
		set(q.keys.index(rec.ID, rec.Run), []byte(ready)),
	}, q.cfg.ApplyTimeout)
}

// bury moves an exhausted item into the dead-letter queue in the same entry that
// takes it out of this one. It lands deliverable with attempts reset, because the
// dead letter counts its own deliveries. The group's lock covers both queues' keys.
func (q *Queue) bury(key string, rec record, now time.Time) error {
	ops, err := q.burying([]buried{{key: key, rec: rec}}, now)
	if err != nil {
		return err
	}
	return q.group.store.Batch(ops, q.cfg.ApplyTimeout)
}

// buried is one item on its way to the dead letter, under the key that holds it.
type buried struct {
	key string
	rec record
}

// burying is the writes that move items into the dead letter, the counters of
// both queues included. The dead letter deduplicates by id and run like any queue.
func (q *Queue) burying(items []buried, now time.Time) ([]raft.BatchOp, error) {
	var ops []raft.BatchOp
	var left, landed int64
	for _, item := range items {
		rec := item.rec
		ops = append(ops, del(item.key), del(q.keys.index(rec.ID, rec.Run)))
		left += int64(len(rec.Data))
		held, lapsed := q.holds(q.dead, rec.ID, rec.Run, now)
		if held {
			continue
		}
		if lapsed != "" {
			ops = append(ops, del(lapsed))
		}
		value, err := record{ID: rec.ID, Run: rec.Run, Data: rec.Data, DeliverAt: now.UnixNano()}.encode()
		if err != nil {
			return nil, err
		}
		dead := q.dead.ready(now, rec.ID, rec.Run)
		ops = append(ops, set(dead, value), set(q.dead.index(rec.ID, rec.Run), []byte(dead)))
		landed += int64(len(rec.Data))
	}
	ops = append(ops, q.holding(q.keys, q.heldBy(q.keys)-left))
	if landed > 0 {
		ops = append(ops, q.holding(q.dead, q.heldBy(q.dead)+landed))
	}
	return ops, nil
}

// held resolves a delivery to the key it is claimed under, refusing one the
// queue no longer recognizes.
func (q *Queue) held(d Delivery) (string, record, error) {
	raw, exists := q.group.store.Get(q.keys.index(d.ID, d.Run))
	if !exists {
		return "", record{}, fmt.Errorf("%w: %q", ErrNotFound, d.ID)
	}

	key := string(raw)
	state, err := q.keys.parse(key)
	if err != nil {
		return "", record{}, err
	}
	if state.state == doneSegment {
		return "", record{}, fmt.Errorf("%w: %q", ErrNotFound, d.ID)
	}
	rec, err := q.load(key)
	if err != nil {
		return "", record{}, err
	}
	if state.state != claimedSegment || rec.Token == "" || rec.Token != d.Token {
		return "", record{}, fmt.Errorf("%w: %q", ErrStaleDelivery, d.ID)
	}
	return key, rec, nil
}

func (q *Queue) load(key string) (record, error) {
	raw, exists := q.group.store.Get(key)
	if !exists {
		return record{}, fmt.Errorf("%w: %q is indexed but missing", ErrCorruptRecord, key)
	}
	return decodeRecord(key, raw)
}

func (q *Queue) sorted(prefix string) ([]string, error) {
	keys, err := q.group.store.Keys(prefix)
	slices.Sort(keys)
	return keys, err
}

// newToken names one delivery. It only has to be unique among the deliveries of
// one item, so that a consumer whose claim expired cannot acknowledge the
// delivery that replaced it.
func newToken(now time.Time) string {
	var b [32]byte
	t := strconv.AppendInt(b[:0], now.UnixNano(), 36)
	t = append(t, '-')
	return string(strconv.AppendUint(t, rand.Uint64(), 36))
}
