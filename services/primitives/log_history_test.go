package primitives

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/linearizable"
	"github.com/taubyte/tau/pkg/raft"
	primitivesclient "github.com/taubyte/tau/services/primitives/client"
)

// idWidth is how wide every id this test appends is, so a log's ids sit end to end
// in one string the model reads by position.
const idWidth = 6

// logCall is what a logIn is.
type logCall uint8

const (
	appending logCall = iota
	reading
	// dropping is retention moving a log's floor, which the history holds as the
	// entry that moves it commits.
	dropping
)

// logIn is one call on a log.
type logIn struct {
	log   string
	kind  logCall
	id    string
	after string
	limit uint32
	// whole is a read made once the log stopped changing, which shows every record
	// it holds after the cursor, up to a page.
	whole bool
	floor uint64
}

// logOut is what a call answered: where an append landed, or that it was never seen
// to; a read's records, or that its cursor was refused.
type logOut struct {
	at      uint64
	unknown bool
	read    []recordAt
	bad     bool
}

// recordAt is one record a read answered, by position.
type recordAt struct {
	at   uint64
	data string
}

// logState is a log: the id of every append that landed, by position, and the
// oldest position it still holds.
type logState struct {
	ids   string
	floor uint64
}

func (s logState) head() uint64 { return uint64(len(s.ids) / idWidth) }

func (s logState) occupant(at uint64) string { return s.ids[at*idWidth : (at+1)*idWidth] }

// holds is where id landed, while the log still holds that position.
func (s logState) holds(id string) (uint64, bool) {
	for at := s.head(); at > s.floor; at-- {
		if s.occupant(at-1) == id {
			return at - 1, true
		}
	}
	return 0, false
}

// logContract is a raft log as log.go and pkg/invoke/wasm's Logs promise it:
//
//   - an append lands once, at the head, and answers its position; an append with an
//     id the log holds answers where that one landed and appends nothing;
//   - an append refused by a node that may not write did nothing; one answered
//     anything else but a position landed once, or not at all;
//   - a read after a cursor answers the records that follow it, in order, with no
//     gap, each the one appended there, at most a page of them; an empty cursor
//     starts at the oldest record held;
//   - a cursor whose records retention dropped is refused, and only such a cursor;
//   - retention moves the floor up, never past the newest record, and an id goes
//     with its record, so an append of it after that lands again.
//
// What a short page means is not settled (see whole): a node answers a read from
// what it has applied, with no barrier, so a read on a follower can be behind. A read
// is held to a page of what the log held at some moment up to the one it is placed
// at; a whole one, to all of it.
type logContract struct{}

func (logContract) Init() logState      { return logState{} }
func (logContract) Key(in logIn) string { return in.log }

func (logContract) Step(s logState, in logIn, out logOut) (logState, bool) {
	switch in.kind {
	case dropping:
		if in.floor < s.floor || in.floor >= s.head() {
			return s, false
		}
		s.floor = in.floor
		return s, true
	case appending:
		if at, held := s.holds(in.id); held {
			return s, out.unknown || out.at == at
		}
		if !out.unknown && out.at != s.head() {
			return s, false
		}
		s.ids += in.id
		return s, true
	}
	return s, s.reads(in, out)
}

func (s logState) reads(in logIn, out logOut) bool {
	head := s.head()
	from := s.floor
	if in.after != "" {
		next, err := decodeCursor(in.after)
		if err != nil {
			return false
		}
		from = next
	}
	if out.bad {
		return in.after != "" && from < s.floor
	}
	if in.whole && from < s.floor {
		return false
	}
	page := pageOf(in.limit)
	if len(out.read) > page {
		return false
	}
	if in.after == "" && !in.whole && len(out.read) > 0 {
		// The floor of the node that answered, which can be behind the log's.
		from = out.read[0].at
		if from > s.floor {
			return false
		}
	}
	for i, r := range out.read {
		at := from + uint64(i)
		if r.at != at || at >= head || s.occupant(at) != r.data {
			return false
		}
	}
	if !in.whole {
		return true
	}
	var want uint64
	if head > from {
		want = min(head-from, uint64(page))
	}
	return uint64(len(out.read)) == want
}

func pageOf(limit uint32) int {
	if limit == 0 || limit > maxPage {
		return maxPage
	}
	return int(limit)
}

// electorate is one raft group several primitives nodes are members of, its entries
// ordered and faulted across terms as lagging keeps them. One member leads at a time;
// each time a fault moves the term, the next term's leader is drawn at random.
type electorate struct {
	*lagging

	mu      sync.Mutex
	leading int
	ids     []libp2ppeer.ID
	draw    *rand.Rand
}

func (e *electorate) leads(at int) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.leading == at
}

func (e *electorate) batch(at int, ops []raft.BatchOp, timeout time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.leading != at {
		return raft.ErrNotLeader
	}
	term := e.termNow()
	err := e.lagging.Batch(ops, timeout)
	if e.termNow() != term {
		e.leading = e.draw.IntN(len(e.ids))
	}
	return err
}

func (e *electorate) barrier(at int, timeout time.Duration) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.leading != at {
		return raft.ErrNotLeader
	}
	return e.lagging.Barrier(timeout)
}

// moveAway has another member lead, in the next term.
func (e *electorate) moveAway() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.nextTerm()
	e.leading = (e.leading + 1 + e.draw.IntN(len(e.ids)-1)) % len(e.ids)
}

func (e *electorate) leader() (libp2ppeer.ID, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if id := e.ids[e.leading]; id != "" {
		return id, nil
	}
	return "", errors.New("no member is known to lead")
}

func (e *electorate) named(at int, id libp2ppeer.ID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ids[at] = id
}

func (l *lagging) nextTerm() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.term++
}

// member is one node's view of an electorate: the group's state, and whether it is
// the member leading.
type member struct {
	*electorate
	at int
}

func (m *member) IsLeader() bool { return m.leads(m.at) }

func (m *member) Leader() (libp2ppeer.ID, error) { return m.leader() }

func (m *member) State() raft.State {
	if m.IsLeader() {
		return raft.Leader
	}
	return raft.Follower
}

func (m *member) Leadership() (raft.Leadership, bool) {
	lead, _ := m.MockCluster.Leadership()
	return lead, m.IsLeader()
}

func (m *member) Batch(ops []raft.BatchOp, timeout time.Duration) error {
	return m.batch(m.at, ops, timeout)
}

func (m *member) Set(key string, value []byte, timeout time.Duration) error {
	return m.Batch([]raft.BatchOp{{Set: &raft.SetCommand{Key: key, Value: value}}}, timeout)
}

func (m *member) Delete(key string, timeout time.Duration) error {
	return m.Batch([]raft.BatchOp{{Delete: &raft.DeleteCommand{Key: key}}}, timeout)
}

func (m *member) Barrier(timeout time.Duration) error { return m.barrier(m.at, timeout) }

func (m *member) stepDown() {
	if m.IsLeader() {
		m.moveAway()
	}
}

// floors is the group's state as entries commit, each entry that moves a log's floor
// recorded as retention dropping what lies below it, from just before it applies to
// just after.
type floors struct {
	*raft.MockCluster
	history *linearizable.History[logIn, logOut]
	// logs is each log's name by its floor key.
	logs map[string]string
}

func (f floors) Batch(ops []raft.BatchOp, timeout time.Duration) error {
	var drops []linearizable.Call[logIn, logOut]
	for _, op := range ops {
		if op.Set == nil {
			continue
		}
		name, ok := f.logs[op.Set.Key]
		if !ok {
			continue
		}
		floor, err := strconv.ParseUint(string(op.Set.Value), 10, 64)
		if err != nil {
			// No log has this floor, so the model refuses it.
			floor = math.MaxUint64
		}
		drops = append(drops, f.history.Call(logIn{log: name, kind: dropping, floor: floor}))
	}
	err := f.MockCluster.Batch(ops, timeout)
	for _, d := range drops {
		d.Return(logOut{})
	}
	return err
}

// arm is one way a worker's backing reaches one node: the node's own tier, or a
// stream to it.
type arm interface {
	wasmtier.Logs
	Close() error
}

// inProcess is a node's own tier, which holds nothing to release.
type inProcess struct{ *Tier }

func (inProcess) Close() error { return nil }

// fleet is the primitives nodes a caller reaches, and a caller on a node of its own.
type fleet struct {
	nodes  []*harness
	caller *primitivesclient.Client
}

func (f fleet) pick(r *rand.Rand) (arm, error) {
	node := f.nodes[r.IntN(len(f.nodes))]
	if r.IntN(2) == 0 {
		return inProcess{node.Local()}, nil
	}
	remote, err := f.caller.At(node.host.ID())
	if err != nil {
		return nil, err
	}
	return remote, nil
}

// tally counts outcomes by kind, from every caller at once.
type tally struct {
	mu sync.Mutex
	n  map[string]int
}

func (t *tally) add(kind string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.n == nil {
		t.n = map[string]int{}
	}
	t.n[kind]++
}

func (t *tally) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	parts := make([]string, 0, len(t.n))
	for _, kind := range slices.Sorted(maps.Keys(t.n)) {
		parts = append(parts, fmt.Sprintf("%s %d", kind, t.n[kind]))
	}
	return strings.Join(parts, ", ")
}

func kindOf(err error) string {
	switch {
	case errors.Is(err, ErrUncertain):
		return "uncertain"
	case errors.Is(err, ErrNotLeading):
		return "not leading"
	case rpc.Unreached(err):
		return "unreached"
	}
	return connect.CodeOf(err).String()
}

// appendAgain is Backing.Append (services/worker/primitive): the same id asked again,
// of whichever node is picked then, while the answer is a retry, until another answer
// or the bound. Its pauses are shorter, which changes nothing it decides.
//
// Each attempt is a call on the log. One answered with a position landed there, or
// found its id there. One refused by a node that may not write, or that reached no
// node, did nothing. Any other may have landed, no later than the attempt that is
// answered, which settles the log before it looks for its id; or at any time, when
// none is.
func appendAgain(t testing.TB, ctx context.Context, f fleet, r *rand.Rand, h *linearizable.History[logIn, logOut], log logged, id string, seen *tally) (string, error) {
	retry := rpc.Retry{First: 5 * time.Millisecond, Max: 100 * time.Millisecond, For: 20 * time.Second}
	pause, until := retry.First, time.Now().Add(retry.For)
	var maybe []linearizable.Call[logIn, logOut]
	for {
		via, err := f.pick(r)
		if err != nil {
			settled(maybe, false)
			return "", err
		}
		call := h.Call(logIn{log: log.name, kind: appending, id: id})
		cursor, err := via.Append(ctx, log.grant, id, []byte(id))
		via.Close()
		switch {
		case err == nil:
			at, err := positionOf(cursor)
			if err != nil {
				t.Errorf("an append of %s answered %q, which is no position: %v", id, cursor, err)
				call.Lost(logOut{unknown: true})
				settled(maybe, false)
				return "", err
			}
			call.Return(logOut{at: at})
			settled(maybe, true)
			return cursor, nil
		case errors.Is(err, ErrNotLeading), rpc.Unreached(err):
		default:
			maybe = append(maybe, call)
		}
		seen.add("attempt " + kindOf(err))
		if !(primitivesclient.Writes{}).Again(err) || time.Now().Add(pause).After(until) {
			settled(maybe, false)
			return "", err
		}

		wait := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			wait.Stop()
			settled(maybe, false)
			return "", err
		case <-wait.C:
		}
		pause = min(2*pause, retry.Max)
	}
}

// settled ends the attempts that may have landed: once the attempt that settled them
// is answered, or never.
func settled(maybe []linearizable.Call[logIn, logOut], answered bool) {
	for _, call := range maybe {
		if answered {
			call.Return(logOut{unknown: true})
		} else {
			call.Lost(logOut{unknown: true})
		}
	}
}

func positionOf(cursor string) (uint64, error) {
	if cursor == "" {
		return 0, errors.New("an empty cursor")
	}
	next, err := decodeCursor(cursor)
	if err != nil {
		return 0, err
	}
	return next - 1, nil
}

func recordsAt(records []wasmtier.Record) ([]recordAt, error) {
	out := make([]recordAt, 0, len(records))
	for _, r := range records {
		at, err := positionOf(r.Cursor)
		if err != nil {
			return nil, err
		}
		out = append(out, recordAt{at: at, data: string(r.Data)})
	}
	return out, nil
}

// logged is one log this test writes, by the name the model keys it by.
type logged struct {
	name  string
	grant invoke.Grant
}

// cursors is every position an append was answered with, by log, for readers to
// read after.
type cursors struct {
	mu sync.Mutex
	by map[string][]string
}

func (c *cursors) add(log, cursor string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.by == nil {
		c.by = map[string][]string{}
	}
	c.by[log] = append(c.by[log], cursor)
}

func (c *cursors) any(log string, r *rand.Rand) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	held := c.by[log]
	if len(held) == 0 {
		return ""
	}
	return held[r.IntN(len(held))]
}

// A LOG IS ONE ORDER IN WHICH EACH ID LANDS ONCE: appenders retrying with their ids as
// a worker's backing does, some sending one id twice at once or again later, and
// readers following the logs, all through three nodes of one raft group whose lead
// moves twice on its own and again at every fault raft can produce, while retention
// drops what one log outlives. Every answer is explained by one order of the calls.
func TestGauntletALogIsOneOrderInWhichEachIDLandsOnce(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("PRIMITIVES_SEED"); s != "" {
		parsed, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatalf("PRIMITIVES_SEED=%q: %v", s, err)
		}
		seed = parsed
	}
	t.Logf("seed %d: run again with PRIMITIVES_SEED=%d", seed, seed)

	var h linearizable.History[logIn, logOut]
	logs := []logged{{name: "audit", grant: grantFor(auditID)}, {name: "traces", grant: grantFor(tracesID)}}
	traces := Spec{Project: projectID, Environment: "prod", Type: logType, Name: tracesID}

	const size = 3
	lag := newLagging(rare{r: rand.New(rand.NewPCG(seed, 1))})
	lag.applies = floors{MockCluster: lag.MockCluster, history: &h, logs: map[string]string{
		floorKey(auditSpec().Prefix()): "audit",
		floorKey(traces.Prefix()):      "traces",
	}}
	group := &electorate{lagging: lag, ids: make([]libp2ppeer.ID, size), draw: rand.New(rand.NewPCG(seed, 2))}

	n := newNetwork(t)
	records, tick := newStores(), newClock()
	nodes := make([]*harness, 0, size)
	for at := range size {
		node := startingIn(t, n, &member{electorate: group, at: at}, withRecords(records.open), withClock(tick.now))
		group.named(at, node.host.ID())
		nodes = append(nodes, node)
	}
	f := fleet{nodes: nodes, caller: primitivesclient.New(n.instance(t))}
	ctx := t.Context()

	const appenders, appends, readers, reads, sweeps = 4, 30, 2, 30, 6
	const total = appenders*appends + readers*reads
	var (
		made     atomic.Int64
		wg       sync.WaitGroup
		seen     tally
		answered cursors
	)
	appendOne := func(r *rand.Rand, log logged, id string) (cursor string) {
		cursor, err := appendAgain(t, ctx, f, r, &h, log, id, &seen)
		if err != nil {
			seen.add("gave up " + kindOf(err))
			if !(primitivesclient.Writes{}).Again(err) {
				t.Logf("an append of %s gave up on an answer that is not a retry: %v", id, err)
			}
			return ""
		}
		answered.add(log.name, cursor)
		return cursor
	}

	for c := range appenders {
		r := rand.New(rand.NewPCG(seed, uint64(10+c)))
		wg.Go(func() {
			var mine []logged
			var ids []string
			for i := range appends {
				log := logs[r.IntN(len(logs))]
				id := fmt.Sprintf("%02d.%03d", c, i)
				switch roll := r.IntN(8); {
				case roll == 0 && len(ids) > 0:
					// Again, later: a caller that asks again after it was answered.
					k := r.IntN(len(ids))
					seen.add("repeated")
					appendOne(r, mine[k], ids[k])
				case roll == 1:
					// Twice at once: a retry sent while the first attempt still runs.
					twin := rand.New(rand.NewPCG(r.Uint64(), r.Uint64()))
					var both sync.WaitGroup
					both.Go(func() { appendOne(twin, log, id) })
					appendOne(r, log, id)
					both.Wait()
					seen.add("twinned")
					mine, ids = append(mine, log), append(ids, id)
				default:
					appendOne(r, log, id)
					mine, ids = append(mine, log), append(ids, id)
				}
				made.Add(1)
			}
		})
	}

	// readOne reads log after a cursor and answers the cursor to read after next.
	readOne := func(r *rand.Rand, log logged, after string) string {
		limit := []uint32{0, 1, 2, 3, 5, 8}[r.IntN(6)]
		via, err := f.pick(r)
		if err != nil {
			t.Errorf("no node to read from: %v", err)
			return after
		}
		defer via.Close()
		call := h.Call(logIn{log: log.name, kind: reading, after: after, limit: limit})
		read, err := via.Read(ctx, log.grant, after, limit)
		switch {
		case errors.Is(err, wasmtier.ErrBadCursor):
			call.Return(logOut{bad: true})
			seen.add("bad cursor")
			return ""
		case err != nil:
			seen.add("read " + kindOf(err))
			return after
		}
		at, err := recordsAt(read)
		if err != nil {
			t.Errorf("a read answered a record with no position: %v", err)
			return after
		}
		call.Return(logOut{read: at})
		if len(read) == 0 {
			return after
		}
		return read[len(read)-1].Cursor
	}
	for c := range readers {
		r := rand.New(rand.NewPCG(seed, uint64(20+c)))
		wg.Go(func() {
			after := map[string]string{}
			for range reads {
				log := logs[r.IntN(len(logs))]
				switch r.IntN(6) {
				case 0:
					after[log.name] = ""
				case 1:
					after[log.name] = answered.any(log.name, r)
				}
				after[log.name] = readOne(r, log, after[log.name])
				made.Add(1)
			}
		})
	}

	// The lead moves away a third of the way in and again at two thirds, beside
	// every move a fault makes.
	wg.Go(func() {
		for third := int64(1); third <= 2; third++ {
			for made.Load() < third*total/3 {
				time.Sleep(time.Millisecond)
			}
			group.moveAway()
		}
	})

	// Retention: the clock moves on and every node runs its pass, which only the
	// leader acts on. traces keeps an hour.
	wg.Go(func() {
		for step := int64(1); step <= sweeps; step++ {
			for made.Load() < step*total/(sweeps+1) {
				time.Sleep(time.Millisecond)
			}
			tick.advance(25 * time.Minute)
			for _, node := range nodes {
				node.cycle(ctx)
			}
		}
	})
	wg.Wait()

	// THE LOGS STOP CHANGING. Raft settles what it still holds once a last append on
	// each commits, and then a read shows the whole log. A last append that gives up
	// is made again under an id of its own, as a caller would make it.
	group.setFaults(&script{})
	r := rand.New(rand.NewPCG(seed, 30))
	reader := nodes[0].Local()
	for _, log := range logs {
		var last string
		for n := 999; last == ""; n-- {
			if n < 990 {
				t.Fatalf("no last append on %s landed: %s", log.name, seen.String())
			}
			last = appendOne(r, log, fmt.Sprintf("99.%03d", n))
		}
		deadline := time.Now().Add(10 * time.Second)
		for !shows(ctx, reader, log.grant, last) {
			if time.Now().After(deadline) {
				t.Fatalf("%s never showed its last append", log.name)
			}
			time.Sleep(10 * time.Millisecond)
		}
		const limit = 7
		deadline = time.Now().Add(10 * time.Second)
		for after := ""; ; {
			call := h.Call(logIn{log: log.name, kind: reading, after: after, limit: limit, whole: true})
			read, err := reader.Read(ctx, log.grant, after, limit)
			if (primitivesclient.Reads{}).Again(err) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			if err != nil {
				t.Fatalf("reading the whole of %s: %v", log.name, err)
			}
			at, err := recordsAt(read)
			if err != nil {
				t.Fatalf("a read answered a record with no position: %v", err)
			}
			call.Return(logOut{read: at})
			if len(read) < limit {
				break
			}
			after = read[len(read)-1].Cursor
		}
	}

	ops := h.Ops()
	var drops int
	for _, op := range ops {
		if op.In.kind == dropping {
			drops++
		}
	}
	t.Logf("%d calls, %d retention drops, term %d: %s", len(ops), drops, lag.termNow(), seen.String())
	for _, failed := range linearizable.CheckKeyed(logContract{}, ops) {
		var b strings.Builder
		for _, op := range ops {
			if op.In.log == failed.Key {
				fmt.Fprintf(&b, "\n  %s", described(op))
			}
		}
		t.Errorf("%s is not one order in which each id lands once (seed %d); the longest order found explains %d of its calls:%s",
			failed.Key, seed, len(failed.Order), b.String())
	}
}

// shows says whether the log, read from its oldest record, reaches the record at
// cursor.
func shows(ctx context.Context, via wasmtier.Logs, grant invoke.Grant, cursor string) bool {
	for after := ""; ; {
		read, err := via.Read(ctx, grant, after, 0)
		if err != nil {
			return false
		}
		for _, record := range read {
			if record.Cursor == cursor {
				return true
			}
		}
		if len(read) < maxPage {
			return false
		}
		after = read[len(read)-1].Cursor
	}
}

func described(op linearizable.Op[logIn, logOut]) string {
	ret := strconv.FormatInt(op.Return, 10)
	if op.Return == linearizable.Never {
		ret = "never"
	}
	at := fmt.Sprintf("[%d,%s]", op.Call, ret)
	switch op.In.kind {
	case dropping:
		return fmt.Sprintf("%s retention moved the floor to %d", at, op.In.floor)
	case appending:
		if op.Out.unknown {
			return fmt.Sprintf("%s append %s, never answered", at, op.In.id)
		}
		return fmt.Sprintf("%s append %s at %d", at, op.In.id, op.Out.at)
	}
	after := "the start"
	if op.In.after != "" {
		if p, err := positionOf(op.In.after); err == nil {
			after = strconv.FormatUint(p, 10)
		}
	}
	what := "read"
	if op.In.whole {
		what = "whole read"
	}
	if op.Out.bad {
		return fmt.Sprintf("%s %s after %s: bad cursor", at, what, after)
	}
	held := make([]string, 0, len(op.Out.read))
	for _, r := range op.Out.read {
		held = append(held, fmt.Sprintf("%d:%s", r.at, r.data))
	}
	return fmt.Sprintf("%s %s after %s, limit %d: [%s]", at, what, after, op.In.limit, strings.Join(held, " "))
}

type logOp = linearizable.Op[logIn, logOut]

func appended(id string, at uint64) logOp {
	return logOp{In: logIn{log: "l", kind: appending, id: id}, Out: logOut{at: at}}
}

func unanswered(id string) logOp {
	return logOp{In: logIn{log: "l", kind: appending, id: id}, Out: logOut{unknown: true}, Return: linearizable.Never}
}

func dropped(floor uint64) logOp {
	return logOp{In: logIn{log: "l", kind: dropping, floor: floor}}
}

// readAfter is a read after the record at position after, or from the start for a
// negative one.
func readAfter(after int, limit uint32, whole bool, held ...recordAt) logOp {
	in := logIn{log: "l", kind: reading, limit: limit, whole: whole}
	if after >= 0 {
		in.after = encodeCursor(uint64(after))
	}
	return logOp{In: in, Out: logOut{read: held}}
}

func refusedAfter(after uint64) logOp {
	return logOp{In: logIn{log: "l", kind: reading, after: encodeCursor(after)}, Out: logOut{bad: true}}
}

// inOrder is ops made one after another, each answered before the next is made.
func inOrder(ops ...logOp) []logOp {
	for i := range ops {
		ops[i].Call = int64(2*i + 1)
		if ops[i].Return != linearizable.Never {
			ops[i].Return = int64(2*i + 2)
		}
	}
	return ops
}

// THE MODEL REFUSES WHAT A LOG NEVER DOES, so a history it explains says something.
func TestTheLogContractRefusesWhatALogNeverDoes(t *testing.T) {
	const a, b, c = "aaaaaa", "bbbbbb", "cccccc"
	explains := func(ops ...logOp) bool {
		return linearizable.Check(logContract{}, inOrder(ops...)).Linearizable
	}

	require.True(t, explains(appended(a, 0), appended(b, 1), appended(a, 0),
		readAfter(-1, 0, true, recordAt{0, a}, recordAt{1, b}), readAfter(0, 0, true, recordAt{1, b})))
	require.False(t, explains(appended(a, 0), appended(b, 0)), "two appends at one position")
	require.False(t, explains(appended(a, 0), appended(a, 1)), "an id that landed twice")
	require.False(t, explains(appended(a, 1)), "an append past the head")

	require.False(t, explains(appended(a, 0), readAfter(-1, 0, false, recordAt{0, b})), "a record never appended")
	require.False(t, explains(appended(a, 0), appended(b, 1), appended(c, 2),
		readAfter(-1, 0, false, recordAt{0, a}, recordAt{2, c})), "a gap")
	require.False(t, explains(appended(a, 0), appended(b, 1),
		readAfter(-1, 0, false, recordAt{1, b}, recordAt{0, a})), "out of order")
	require.False(t, explains(appended(a, 0), appended(b, 1),
		readAfter(-1, 1, false, recordAt{0, a}, recordAt{1, b})), "more than a page")
	require.True(t, explains(appended(a, 0), appended(b, 1), readAfter(-1, 0, false, recordAt{0, a})),
		"a node behind the log answers a page of what it has")
	require.False(t, explains(appended(a, 0), appended(b, 1), readAfter(-1, 0, true, recordAt{0, a})),
		"a whole read short of the head")

	require.False(t, explains(appended(a, 0), refusedAfter(0)), "a cursor refused that retention never passed")
	require.True(t, explains(appended(a, 0), appended(b, 1), appended(c, 2), dropped(2), refusedAfter(0)))
	require.False(t, explains(appended(a, 0), appended(b, 1), dropped(2)), "the newest record dropped")
	require.False(t, explains(appended(a, 0), appended(b, 1), appended(c, 2), dropped(2), dropped(1)),
		"a floor that moved down")

	require.True(t, explains(appended(a, 0), appended(b, 1), appended(c, 2), dropped(2),
		appended(a, 3), appended(c, 2), readAfter(-1, 0, true, recordAt{2, c}, recordAt{3, a})),
		"an id retention dropped lands anew, and one it kept answers where it is")
	require.False(t, explains(appended(a, 0), appended(b, 1), dropped(1), appended(b, 2)), "an id still held, appended again")
	require.True(t, explains(appended(a, 0), appended(b, 1), dropped(1), readAfter(-1, 0, false, recordAt{0, a})),
		"a node behind the floor")
	require.False(t, explains(appended(a, 0), appended(b, 1), dropped(1), readAfter(-1, 0, true, recordAt{0, a}, recordAt{1, b})),
		"a whole read below the floor")

	require.True(t, explains(unanswered(a), readAfter(-1, 0, true, recordAt{0, a})), "an unanswered append that landed")
	require.True(t, explains(unanswered(a), readAfter(-1, 0, true)), "an unanswered append that never did")
	require.False(t, explains(unanswered(a), appended(b, 0), readAfter(-1, 0, true, recordAt{0, b}, recordAt{1, a}, recordAt{2, a})),
		"an unanswered append that landed twice")
}

// stalling is a record store whose next Put can be held once it has written.
type stalling struct {
	*stores

	mu   sync.Mutex
	next *paused
}

func (s *stalling) holdNextPut() *paused {
	p := &paused{read: make(chan struct{}), resume: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = p
	return p
}

func (s *stalling) open(path string) (kvdb.Instance, error) {
	db, err := s.stores.open(path)
	if err != nil {
		return nil, err
	}
	return &stalledDB{Instance: db, by: s}, nil
}

type stalledDB struct {
	kvdb.Instance
	by *stalling
}

func (d *stalledDB) Put(ctx context.Context, key string, v []byte) error {
	err := d.Instance.Put(ctx, key, v)
	d.by.mu.Lock()
	p := d.by.next
	d.by.next = nil
	d.by.mu.Unlock()
	if p != nil {
		close(p.read)
		<-p.resume
	}
	return err
}

// Two attempts at one append, on the leader that loses the lead while it writes and on
// the next one, write the same bytes at the same position. The first stands down and
// takes back what it wrote, which must not be what the second published.
func TestAnAppendThatStandsDownLeavesTheRecordTheNextLeaderPublished(t *testing.T) {
	group := &electorate{lagging: newLagging(&script{}), ids: make([]libp2ppeer.ID, 2), draw: rand.New(rand.NewPCG(1, 1))}
	n := newNetwork(t)
	records, tick := &stalling{stores: newStores()}, newClock()
	a := startingIn(t, n, &member{electorate: group, at: 0}, withRecords(records.open), withClock(tick.now))
	group.named(0, a.host.ID())
	b := startingIn(t, n, &member{electorate: group, at: 1}, withRecords(records.open), withClock(tick.now))
	group.named(1, b.host.ID())
	ctx := t.Context()
	audit := grantFor(auditID)

	held := records.holdNextPut()
	first := make(chan error, 1)
	go func() {
		_, err := a.records.append(ctx, auditSpec(), "x", []byte("x"))
		first <- err
	}()
	<-held.read

	group.moveAway()
	cursor, err := b.Local().Append(ctx, audit, "x", []byte("x"))
	require.NoError(t, err)
	require.Equal(t, encodeCursor(0), cursor)

	close(held.resume)
	require.ErrorIs(t, <-first, ErrNotLeading)

	read, err := b.Local().Read(ctx, audit, "", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"x"}, payloads(read), "the record the next leader published is still there")
}

// rare is faults at random, rarer than dice's, since here every caller retries
// through them at once.
type rare struct{ r *rand.Rand }

func (d rare) next() fault {
	switch n := d.r.IntN(100); {
	case n < 88:
		return confirmed
	case n < 91:
		return refused
	case n < 94:
		return landsLate
	case n < 97:
		return lost
	}
	return slow
}
