package kvdb

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	ds "github.com/ipfs/go-datastore"
	query "github.com/ipfs/go-datastore/query"
	"github.com/stretchr/testify/require"
)

// kernel rechecks kvdb's promises every step of a run. It reads what an outside
// observer can: what each replica answers, the elements its store holds, decoded
// here from the layout set.go documents, the dots it says it has merged, and the
// run's record of the operations and of what each one is free to lose. It decides
// nothing a replica decides: the store is the thing checked, so the kernel shares
// none of its code.
//
//   - a replica holds only values some replica put;
//   - a replica answers, at each key, its live element of highest priority, ties
//     to the greatest value, and nothing where it holds none;
//   - a write nobody removed is live on a correct replica while one that held it
//     is up and was not replaced;
//   - a replica that has merged a removal holds none of what it removed, while the
//     removal is within its time;
//   - replicas that have merged the same dots hold the same values, but those the
//     record frees;
//   - after a quiesce every correct replica holds the same state, and what is live
//     is what the operations say.
type kernel struct {
	t testing.TB
	h history
	// holders are, per write nobody removed, the correct replicas it was live on
	// at the last step, and freed the writes that went with all of them.
	holders map[*propPut]map[int]bool
	freed   map[*propPut]bool
}

// A history is what a refusal reports beside itself: the steps that led to it.
type history interface {
	tail() string
}

type traceLines []string

func (l *traceLines) tail() string {
	lines := *l
	if len(lines) > 400 {
		lines = lines[len(lines)-400:]
	}
	return strings.Join(lines, "\n")
}

func newKernel(t testing.TB, h history) *kernel {
	return &kernel{t: t, h: h, holders: map[*propPut]map[int]bool{}, freed: map[*propPut]bool{}}
}

func (k *kernel) refuse(format string, args ...any) {
	k.t.Helper()
	k.t.Fatalf("kernel: %s\ntrace:\n%s", fmt.Sprintf(format, args...), k.h.tail())
}

// kernelElems is where a store opened under the tests' namespace keeps its live
// elements: /e/<key segment>/<dot segment>, a varint priority, at and ttl, then
// the value.
const kernelElems = "/crdttest/s/e"

// kernelEdge is how far apart correct replicas may judge one instant: their
// clocks differ by up to S, and a fleet time may be a delivery and two ticks stale.
const kernelEdge = 2*simS + simD + 2*propTick

type heldElem struct {
	priority uint64
	value    string
}

// sight is a replica as the kernel saw it at one step.
type sight struct {
	name   string
	held   map[string]bool
	merged string
}

func (k *kernel) elements(store ds.Datastore) []heldElem {
	k.t.Helper()
	res, err := store.Query(context.Background(), query.Query{Prefix: kernelElems})
	if err != nil {
		k.t.Fatal(err)
	}
	entries, err := res.Rest()
	if err != nil {
		k.t.Fatal(err)
	}
	out := make([]heldElem, 0, len(entries))
	for _, e := range entries {
		var stamps [3]uint64
		b := e.Value
		for j := range stamps {
			v, n := binary.Uvarint(b)
			if n <= 0 {
				k.refuse("the element at %s does not decode", e.Key)
				return nil
			}
			stamps[j], b = v, b[n:]
		}
		out = append(out, heldElem{priority: stamps[0], value: string(b)})
	}
	return out
}

// merged is the dots r says it has merged, one line per incarnation.
func merged(r *Datastore) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	lines := make([]string, 0, len(r.cc.inc))
	for rep, kn := range r.cc.inc {
		lines = append(lines, fmt.Sprintf("%x %v", rep, kn.spans))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// look reads r and checks what it answers against what it holds. keyOf is the key
// each value written was put at.
func (k *kernel) look(name string, r *Datastore, keyOf map[string]string) sight {
	k.t.Helper()
	s := sight{name: name, held: map[string]bool{}, merged: merged(r)}
	best := map[string]heldElem{}
	for _, e := range k.elements(r.store) {
		key, ok := keyOf[e.value]
		if !ok {
			k.refuse("%s holds %q, which no replica put", name, e.value)
			continue
		}
		s.held[e.value] = true
		if b, ok := best[key]; !ok || e.priority > b.priority || (e.priority == b.priority && e.value > b.value) {
			best[key] = e
		}
	}
	keys := map[string]bool{}
	for _, key := range keyOf {
		keys[key] = true
	}
	for key := range keys {
		got, err := r.Get(context.Background(), ds.NewKey(key))
		want, holds := best[key]
		switch {
		case err != nil && !errors.Is(err, ds.ErrNotFound):
			k.t.Fatal(err)
		case !holds && err == nil:
			k.refuse("%s answers %s=%s, holding nothing there", name, key, got)
		case holds && err != nil:
			k.refuse("%s answers nothing at %s, holding %s there", name, key, want.value)
		case holds && string(got) != want.value:
			k.refuse("%s answers %s=%s, where its winning element holds %s (priority %d)", name, key, got, want.value, want.priority)
		}
	}
	return s
}

// agree refuses two replicas that have merged the same dots and hold different
// values, leaving out the values free.
func (k *kernel) agree(sights []sight, free map[string]bool) {
	k.t.Helper()
	first := map[string]sight{}
	for _, s := range sights {
		o, ok := first[s.merged]
		if !ok {
			first[s.merged] = s
			continue
		}
		var diff []string
		for v := range s.held {
			if !o.held[v] && !free[v] {
				diff = append(diff, fmt.Sprintf("%s holds %s", s.name, v))
			}
		}
		for v := range o.held {
			if !s.held[v] && !free[v] {
				diff = append(diff, fmt.Sprintf("%s holds %s", o.name, v))
			}
		}
		if len(diff) > 0 {
			sort.Strings(diff)
			k.refuse("%s and %s have merged the same dots and hold different values: %s", o.name, s.name, strings.Join(diff, ", "))
		}
	}
}

// observe checks every replica of the fleet after a step.
func (k *kernel) observe(f *propFleet) {
	k.t.Helper()
	keyOf := make(map[string]string, len(f.puts))
	for v, p := range f.puts {
		keyOf[v] = p.key
	}
	sights := map[int]sight{}
	var correct []sight
	for _, i := range f.live() {
		s := k.look(fmt.Sprintf("r%d", i), f.reps[i].r, keyOf)
		sights[i] = s
		if i != f.wrong {
			correct = append(correct, s)
		}
	}
	k.kept(f, sights)
	k.removed(f, sights)
	k.agree(correct, f.free())
}

// kept refuses a write nobody removed that is live on no correct replica while
// one that held it at the last step is up and was not replaced since.
func (k *kernel) kept(f *propFleet, sights map[int]sight) {
	k.t.Helper()
	named := map[*propPut]bool{}
	for _, rm := range f.rems {
		for _, p := range rm.removes {
			named[p] = true
		}
	}
	for _, p := range f.puts {
		if p.byWrong || named[p] || k.freed[p] {
			continue
		}
		was, ok := k.holders[p]
		if !ok {
			was = map[int]bool{p.author: true}
		}
		now := map[int]bool{}
		for i, s := range sights {
			if i != f.wrong && s.held[p.value] {
				now[i] = true
			}
		}
		if len(now) > 0 {
			k.holders[p] = now
			continue
		}
		for i := range was {
			if f.reps[i] != nil && !f.replaced[i] {
				k.refuse("%s=%s is live on no correct replica, though r%d held it and was not replaced", p.key, p.value, i)
			}
		}
		k.freed[p] = true
		delete(k.holders, p)
	}
}

// removed refuses a correct replica that has merged a removal within its time and
// still holds a value it removed. A wrong clock's removals and values hurt only
// their writer.
func (k *kernel) removed(f *propFleet, sights map[int]sight) {
	k.t.Helper()
	now := f.now()
	for _, rm := range f.rems {
		if rm.byWrong || !now.Add(kernelEdge).Before(rm.at.Add(rm.ttl)) {
			continue
		}
		for _, i := range f.correct() {
			if !f.reps[i].r.covered(rm.dot) {
				continue
			}
			for _, p := range rm.removes {
				if !p.byWrong && sights[i].held[p.value] {
					k.refuse("r%d has merged the removal %s of %s and still holds %s", i, rm.dot, rm.key, p.value)
				}
			}
		}
	}
}

// converged checks the fleet after a quiesce: every correct replica holds the same
// state, and a value is live exactly when the operations say, but where the record
// frees it.
func (k *kernel) converged(f *propFleet, when string) {
	k.t.Helper()
	correct := f.correct()
	if len(correct) == 0 {
		return
	}
	for _, i := range correct {
		if f.reps[i].rejoining() {
			k.refuse("%s: r%d is still rejoining", when, i)
		}
	}
	// Each replica forgets by its own clock: whatever expires within kernelEdge
	// of the drop clocks may be forgotten on one and not yet on another.
	// Everything else must be identical.
	edge := expiryEdge{lo: ^uint64(0), w: durationMillis(kernelEdge), margin: durationMillis(simMargin)}
	for _, i := range correct {
		d := f.reps[i].r.dropClockNow()
		edge.lo, edge.hi = min(edge.lo, d), max(edge.hi, d)
	}
	ref := correct[0]
	want := comparableState(k.t, f.reps[ref].r, edge)
	for _, i := range correct[1:] {
		if got := comparableState(k.t, f.reps[i].r, edge); got != want {
			k.refuse("%s: r%d diverged from r%d:\n--- r%d\n%s\n--- r%d\n%s", when, i, ref, ref, want, i, got)
		}
	}
	live := map[string]bool{}
	for _, e := range k.elements(f.reps[ref].r.store) {
		live[e.value] = true
	}
	for _, p := range f.puts {
		free := p.fragile || p.byWrong
		removed := false
		for _, rm := range f.rems {
			for _, q := range rm.removes {
				if q != p {
					continue
				}
				if rm.fragile || rm.byWrong || rm.mayReturn[p] {
					free = true
				} else {
					removed = true
				}
			}
		}
		switch {
		case removed && live[p.value]:
			k.refuse("%s: %s=%s was removed and is live on every correct replica", when, p.key, p.value)
		case !removed && !live[p.value] && !free:
			k.refuse("%s: %s=%s was never removed and is lost", when, p.key, p.value)
		}
	}
}

// expiryEdge is the window around the replicas' drop clocks where a record may be
// forgotten on one and not yet on another.
type expiryEdge struct {
	lo, hi, w, margin uint64
}

func (e expiryEdge) near(expires uint64) bool {
	at := expires + e.margin
	return at+e.w >= e.lo && at <= e.hi+e.w
}

// comparableState leaves out pending removals and context entries near enough
// to expiry that replicas may differ on them.
func comparableState(t testing.TB, r *Datastore, edge expiryEdge) string {
	t.Helper()
	ctx := context.Background()
	var lines []string
	add := func(prefix ds.Key, label string, keep func(k string, v []byte) bool) {
		err := scanStore(ctx, r.store, prefix, func(k string, v []byte) error {
			if keep(k, v) {
				lines = append(lines, fmt.Sprintf("%s %s=%x", label, strings.TrimPrefix(k, prefix.String()), v))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	all := func(string, []byte) bool { return true }
	add(r.set.elemsPrefix(), "elem", all)
	add(r.set.pendingPrefix(), "pending", func(k string, v []byte) bool {
		rm, err := r.set.parsePending(k, v)
		return err != nil || !edge.near(rm.expires())
	})
	add(r.set.namespace.ChildString(keysNs), "value", all)
	sort.Strings(lines)
	r.mu.Lock()
	for _, rep := range r.cc.replicas() {
		kn := r.cc.inc[rep]
		if !edge.near(kn.expires) {
			lines = append(lines, fmt.Sprintf("entry %x %v changed %d expires %d", rep, kn.spans, kn.changed, kn.expires))
		}
	}
	r.mu.Unlock()
	hs, _ := r.heads.List()
	var heads []string
	for _, h := range hs {
		heads = append(heads, h.Cid.String())
	}
	sort.Strings(heads)
	lines = append(lines, "heads "+strings.Join(heads, " "))
	return strings.Join(lines, "\n")
}

// kernelRefusal is a testing.TB that keeps the first thing the kernel refused
// rather than failing on it.
type kernelRefusal struct {
	testing.TB
	said string
}

func (r *kernelRefusal) Fatalf(format string, args ...any) {
	if r.said == "" {
		r.said = fmt.Sprintf(format, args...)
	}
}

// kernelUnder is a fleet of three correct replicas that have heard each other,
// /k0 and /k1 put on two of them, its kernel refusing into what it returns
// rather than failing the test.
func kernelUnder(t *testing.T) (*propFleet, *kernelRefusal) {
	f := newPropFleet(t, 1, false)
	t.Cleanup(f.release)
	for range 3 {
		f.add(0)
	}
	f.advance(20 * propTick)
	f.put(0, "/k0")
	f.put(1, "/k1")
	f.advance(20 * propTick)
	f.settle()
	for _, i := range f.live() {
		require.False(t, f.reps[i].rejoining(), "r%d is still rejoining", i)
		require.Equal(t, merged(f.reps[0].r), merged(f.reps[i].r), "r%d has not merged what r0 has", i)
	}
	r := &kernelRefusal{TB: t}
	f.kernel.t = r
	f.observe()
	require.Empty(t, r.said)
	return f, r
}

func (f *propFleet) putOf(key string) *propPut {
	for _, p := range f.puts {
		if p.key == key {
			return p
		}
	}
	f.t.Fatalf("nothing was put at %s", key)
	return nil
}

func storePut(t testing.TB, r *Datastore, k ds.Key, v []byte) {
	t.Helper()
	require.NoError(t, r.store.Put(context.Background(), k, v))
}

func storeDelete(t testing.TB, r *Datastore, k ds.Key) {
	t.Helper()
	require.NoError(t, r.store.Delete(context.Background(), k))
}

// The kernel's rules, each shown a fleet that broke it: a replica's store is set
// to what a bug would leave, as the raft kernel's tests set a group's state.

func TestTheKernelRefusesAnAnswerThatIsNotTheWinner(t *testing.T) {
	f, r := kernelUnder(t)
	a := f.reps[0].r
	k0, k1 := f.putOf("/k0"), f.putOf("/k1")

	storePut(t, a, a.set.valueKey("/k0"), []byte(k1.value))
	f.observe()
	require.Contains(t, r.said, "r0 answers /k0="+k1.value+", where its winning element holds "+k0.value)

	r.said = ""
	storeDelete(t, a, a.set.valueKey("/k0"))
	f.observe()
	require.Contains(t, r.said, "r0 answers nothing at /k0")

	// A key the replica holds nothing at.
	r.said = ""
	storePut(t, a, a.set.valueKey("/k0"), []byte(k0.value))
	storePut(t, a, a.set.valueKey("/k2"), []byte(k0.value))
	f.puts["x1"] = &propPut{key: "/k2", value: "x1", at: f.now(), byWrong: true, reached: map[int]bool{}}
	f.observe()
	require.Contains(t, r.said, "r0 answers /k2="+k0.value+", holding nothing there")

	// Of two live elements the higher priority wins, and of equal ones the
	// greater value.
	r.said = ""
	f.puts["x2"] = &propPut{key: "/k2", value: "x2", at: f.now(), byWrong: true, reached: map[int]bool{}}
	storePut(t, a, a.set.elemKey("/k2", dot{replica: "x", counter: 1}), encodeMarker(element{priority: 7, value: []byte("x1")}))
	storePut(t, a, a.set.elemKey("/k2", dot{replica: "x", counter: 2}), encodeMarker(element{priority: 7, value: []byte("x2")}))
	storePut(t, a, a.set.valueKey("/k2"), []byte("x1"))
	f.observe()
	require.Contains(t, r.said, "r0 answers /k2=x1, where its winning element holds x2 (priority 7)")

	r.said = ""
	storePut(t, a, a.set.elemKey("/k2", dot{replica: "x", counter: 1}), encodeMarker(element{priority: 8, value: []byte("x1")}))
	f.observe()
	require.Empty(t, r.said)
}

func TestTheKernelRefusesAValueNobodyPut(t *testing.T) {
	f, r := kernelUnder(t)
	b := f.reps[1].r
	storePut(t, b, b.set.elemKey("/k0", dot{replica: "x", counter: 1}), encodeMarker(element{priority: 1, value: []byte("forged")}))
	f.observe()
	require.Contains(t, r.said, `r1 holds "forged", which no replica put`)
}

func TestTheKernelRefusesALostWrite(t *testing.T) {
	f, r := kernelUnder(t)
	p := f.putOf("/k1")
	for _, i := range f.live() {
		a := f.reps[i].r
		storeDelete(t, a, a.set.elemKey(p.key, p.dot))
		storeDelete(t, a, a.set.valueKey(p.key))
	}
	f.observe()
	require.Contains(t, r.said, "/k1="+p.value+" is live on no correct replica")

	// A write goes with the replicas that held it when every one was replaced.
	r.said = ""
	p = f.putOf("/k0")
	for _, i := range f.live() {
		a := f.reps[i].r
		storeDelete(t, a, a.set.elemKey(p.key, p.dot))
		storeDelete(t, a, a.set.valueKey(p.key))
		f.replaced[i] = true
	}
	f.observe()
	require.Empty(t, r.said)
}

func TestTheKernelRefusesARemovalNotHonoured(t *testing.T) {
	f, r := kernelUnder(t)
	p := f.putOf("/k0")
	f.del(0, "/k0")
	f.advance(2 * propTick)
	f.settle()
	require.Empty(t, r.said)
	rm := f.rems[0]
	for _, i := range f.live() {
		require.True(t, f.reps[i].r.covered(rm.dot), "r%d has not merged the removal", i)
	}
	b := f.reps[1].r
	storePut(t, b, b.set.elemKey(p.key, p.dot), encodeMarker(element{priority: 1, value: []byte(p.value)}))
	storePut(t, b, b.set.valueKey(p.key), []byte(p.value))
	f.observe()
	require.Contains(t, r.said, "r1 has merged the removal "+rm.dot.String()+" of /k0 and still holds "+p.value)

	// Past its time a removal binds no more: the residue, a replica that never
	// heard it bringing the value back.
	r.said = ""
	rm.at = f.now().Add(-rm.ttl)
	rm.mayReturn[p] = true
	f.observe()
	require.Empty(t, r.said)
}

func TestTheKernelRefusesReplicasThatMergedTheSameAndHoldDifferently(t *testing.T) {
	f, r := kernelUnder(t)
	// r0 and r1 keep /k1, so the write is not lost; r2 alone dropped it.
	p := f.putOf("/k1")
	c := f.reps[2].r
	storeDelete(t, c, c.set.elemKey(p.key, p.dot))
	storeDelete(t, c, c.set.valueKey(p.key))
	f.observe()
	require.Contains(t, r.said, "r0 and r2 have merged the same dots and hold different values: r0 holds "+p.value)

	r.said = ""
	p.fragile = true
	f.observe()
	require.Empty(t, r.said)
}

func TestTheKernelRefusesAFleetThatDidNotConverge(t *testing.T) {
	f, r := kernelUnder(t)
	f.kernel.converged(f, "now")
	require.Empty(t, r.said)

	p := f.putOf("/k1")
	c := f.reps[2].r
	storeDelete(t, c, c.set.elemKey(p.key, p.dot))
	f.kernel.converged(f, "now")
	require.Contains(t, r.said, "now: r2 diverged from r0")

	r.said = ""
	for _, i := range f.live() {
		a := f.reps[i].r
		storeDelete(t, a, a.set.elemKey(p.key, p.dot))
		storeDelete(t, a, a.set.valueKey(p.key))
	}
	f.kernel.converged(f, "now")
	require.Contains(t, r.said, "now: /k1="+p.value+" was never removed and is lost")

	q := f.putOf("/k0")
	f.del(0, "/k0")
	f.advance(2 * propTick)
	f.settle()
	r.said = ""
	for _, i := range f.live() {
		a := f.reps[i].r
		storePut(t, a, a.set.elemKey(q.key, q.dot), encodeMarker(element{priority: 1, value: []byte(q.value)}))
		storePut(t, a, a.set.valueKey(q.key), []byte(q.value))
	}
	f.kernel.converged(f, "now")
	require.Contains(t, r.said, "now: /k0="+q.value+" was removed and is live on every correct replica")
}
