package kvdb

import (
	"cmp"
	"context"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	ds "github.com/ipfs/go-datastore"
	query "github.com/ipfs/go-datastore/query"
	"github.com/stretchr/testify/require"
)

// kernel rechecks kvdb's promises every step of a run. It reads what an outside
// observer can: what each replica answers; the bytes its store holds, decoded
// here from the layout set.go, dots.go, heads.go and merge.go document; and the
// run's clock and record of the operations and of what each one is free to
// lose. It decides nothing a replica decides and shares none of its code. It
// borrows the dot type, a pair of plain fields, and three reads of a replica's
// memory: the record names each write by the dot and T the replica gives it,
// and the record and seen take each live replica's incarnation from it, which
// no stored byte names before it writes.
//
//   - a replica holds only values some replica put, each at the key it was put
//     at;
//   - a replica answers, at each key, its live element of highest priority, ties
//     to the greatest value, and nothing where it holds none;
//   - a write nobody removed is live on a correct replica while one that held it
//     is up and was not replaced;
//   - a replica that has merged a removal holds none of what it removed, while the
//     removal is within its time;
//   - replicas that have merged the same dots hold the same values, but those the
//     record frees;
//   - replicas that have merged everything there is hold the same state, but for
//     what expires near the run's clock, and what is live is what the
//     operations say;
//   - 3T after the last write, a correct replica keeps no removal pending past
//     its time, at most one block per incarnation the run saw within the
//     longest T, plus one, and waits for no parent but the wrong clock's
//     within their time.
type kernel struct {
	t testing.TB
	h history
	// holders are, per write nobody removed, the correct replicas it was live on
	// at the last step.
	holders map[*propPut]map[int]bool
	freed   map[*propPut]bool
}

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

// A store opened under the tests' namespace keeps its set under kernelSet: live
// elements at /e/<key segment>/<dot segment>, a varint priority, at and ttl,
// then the value; pending removals at /t/<dot segment>/<key segment>, a varint
// at and ttl; each key's answer under /k. Its heads are keyed under kernelHeads,
// and each block it keeps one key under kernelBlocks. A parent it waits for is
// at kernelMissing/<dot segment>, a varint at and ttl, then the parent's cid.
// Its context holds an entry per incarnation at kernelVector/<replica segment>,
// a varint lo, hi, changed and expires, covering (lo, hi]; each span (lo, hi]
// past a gap at kernelCloud/<dot segment of hi>, a varint lo. kernelRejoin is
// there while it rejoins.
// A key segment is "k" and the key in unpadded standard base32; a replica
// segment is "r" and the incarnation in the same; a dot segment is a replica
// segment, a dot, and the counter in 20 digits.
const (
	kernelSet     = "/crdttest/s"
	kernelElems   = kernelSet + "/e"
	kernelPending = kernelSet + "/t"
	kernelAnswers = kernelSet + "/k"
	kernelHeads   = "/crdttest/h"
	kernelBlocks  = "/crdttest/b"
	kernelMissing = "/crdttest/m"
	kernelVector  = "/crdttest/c/v"
	kernelCloud   = "/crdttest/c/d"
	kernelRejoin  = "/crdttest/c/j"
)

var kernelBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// kernelEdge is how far apart correct replicas may judge one instant: their
// clocks differ by up to S, and a fleet time may be a delivery and two ticks stale.
const kernelEdge = 2*simS + simD + 2*propTick

func kernelSegment(seg string, tag byte) (string, error) {
	if seg == "" || seg[0] != tag {
		return "", fmt.Errorf("segment %q is not tagged %c", seg, tag)
	}
	b, err := kernelBase32.DecodeString(seg[1:])
	if err != nil {
		return "", fmt.Errorf("segment %q: %w", seg, err)
	}
	return string(b), nil
}

func kernelDot(seg string) (dot, error) {
	rep, counter, ok := strings.Cut(seg, ".")
	if !ok || len(counter) != 20 {
		return dot{}, fmt.Errorf("dot segment %q", seg)
	}
	replica, err := kernelSegment(rep, 'r')
	if err != nil {
		return dot{}, err
	}
	c, err := strconv.ParseUint(counter, 10, 64)
	if err != nil {
		return dot{}, fmt.Errorf("dot segment %q: %w", seg, err)
	}
	return dot{replica: replica, counter: c}, nil
}

func kernelVarints(b []byte, n int) ([]uint64, []byte, error) {
	out := make([]uint64, n)
	for i := range out {
		v, w := binary.Uvarint(b)
		if w <= 0 {
			return nil, nil, errors.New("a varint does not decode")
		}
		out[i], b = v, b[w:]
	}
	return out, b, nil
}

type heldElem struct {
	key      string
	dot      dot
	priority uint64
	value    string
}

func kernelElem(e query.Entry) (heldElem, error) {
	kseg, dseg, ok := strings.Cut(strings.TrimPrefix(e.Key, kernelElems+"/"), "/")
	if !ok {
		return heldElem{}, errors.New("not /e/<key>/<dot>")
	}
	key, err := kernelSegment(kseg, 'k')
	if err != nil {
		return heldElem{}, err
	}
	d, err := kernelDot(dseg)
	if err != nil {
		return heldElem{}, err
	}
	stamps, value, err := kernelVarints(e.Value, 3)
	if err != nil {
		return heldElem{}, err
	}
	return heldElem{key: key, dot: d, priority: stamps[0], value: string(value)}, nil
}

type heldRemoval struct {
	key     string
	dot     dot
	expires uint64
}

func kernelRemoval(e query.Entry) (heldRemoval, error) {
	dseg, kseg, ok := strings.Cut(strings.TrimPrefix(e.Key, kernelPending+"/"), "/")
	if !ok {
		return heldRemoval{}, errors.New("not /t/<dot>/<key>")
	}
	d, err := kernelDot(dseg)
	if err != nil {
		return heldRemoval{}, err
	}
	key, err := kernelSegment(kseg, 'k')
	if err != nil {
		return heldRemoval{}, err
	}
	stamps, rest, err := kernelVarints(e.Value, 2)
	if err != nil {
		return heldRemoval{}, err
	}
	if len(rest) > 0 {
		return heldRemoval{}, errors.New("bytes past the stamps")
	}
	return heldRemoval{key: key, dot: d, expires: stamps[0] + stamps[1]}, nil
}

type awaitedParent struct {
	dot     dot
	expires uint64
}

func kernelParent(e query.Entry) (awaitedParent, error) {
	d, err := kernelDot(strings.TrimPrefix(e.Key, kernelMissing+"/"))
	if err != nil {
		return awaitedParent{}, err
	}
	stamps, rest, err := kernelVarints(e.Value, 2)
	if err != nil {
		return awaitedParent{}, err
	}
	if len(rest) == 0 {
		return awaitedParent{}, errors.New("no cid past the stamps")
	}
	return awaitedParent{dot: d, expires: stamps[0] + stamps[1]}, nil
}

type heldSpan struct{ lo, hi uint64 }

type heldEntry struct {
	spans   []heldSpan
	changed uint64
	expires uint64
}

// heldContext is a store's context, per incarnation.
type heldContext map[string]*heldEntry

func (c heldContext) covers(d dot) bool {
	e := c[d.replica]
	if e == nil {
		return false
	}
	for _, s := range e.spans {
		if s.lo < d.counter && d.counter <= s.hi {
			return true
		}
	}
	return false
}

func (c heldContext) String() string {
	lines := make([]string, 0, len(c))
	for rep, e := range c {
		lines = append(lines, fmt.Sprintf("%x %v", rep, e.spans))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

func kernelEntry(e query.Entry) (string, *heldEntry, error) {
	rep, err := kernelSegment(strings.TrimPrefix(e.Key, kernelVector+"/"), 'r')
	if err != nil {
		return "", nil, err
	}
	f, _, err := kernelVarints(e.Value, 4)
	if err != nil {
		return "", nil, err
	}
	return rep, &heldEntry{spans: []heldSpan{{lo: f[0], hi: f[1]}}, changed: f[2], expires: f[3]}, nil
}

func kernelCloudSpan(e query.Entry) (dot, uint64, error) {
	d, err := kernelDot(strings.TrimPrefix(e.Key, kernelCloud+"/"))
	if err != nil {
		return dot{}, 0, err
	}
	lo, _, err := kernelVarints(e.Value, 1)
	if err != nil {
		return dot{}, 0, err
	}
	return d, lo[0], nil
}

// context is the context store holds, its spans joined where they overlap or
// touch, since only what they cover matters. A span of an incarnation without
// an entry covers nothing.
func (k *kernel) context(store ds.Datastore) heldContext {
	k.t.Helper()
	c := heldContext{}
	for _, e := range k.entries(store, kernelVector) {
		rep, en, err := kernelEntry(e)
		if err != nil {
			k.refuse("the context entry at %s does not decode: %v", e.Key, err)
			continue
		}
		c[rep] = en
	}
	for _, e := range k.entries(store, kernelCloud) {
		d, lo, err := kernelCloudSpan(e)
		if err != nil {
			k.refuse("the context span at %s does not decode: %v", e.Key, err)
			continue
		}
		if en := c[d.replica]; en != nil {
			en.spans = append(en.spans, heldSpan{lo: lo, hi: d.counter})
		}
	}
	for _, en := range c {
		slices.SortFunc(en.spans, func(a, b heldSpan) int { return cmp.Compare(a.lo, b.lo) })
		joined := en.spans[:1]
		for _, s := range en.spans[1:] {
			if last := &joined[len(joined)-1]; s.lo <= last.hi {
				last.hi = max(last.hi, s.hi)
				continue
			}
			joined = append(joined, s)
		}
		en.spans = joined
	}
	return c
}

func (k *kernel) rejoining(store ds.Datastore) bool {
	k.t.Helper()
	has, err := store.Has(context.Background(), ds.RawKey(kernelRejoin))
	if err != nil {
		k.t.Fatal(err)
	}
	return has
}

func (k *kernel) entries(store ds.Datastore, prefix string) []query.Entry {
	k.t.Helper()
	res, err := store.Query(context.Background(), query.Query{Prefix: prefix})
	if err != nil {
		k.t.Fatal(err)
	}
	entries, err := res.Rest()
	if err != nil {
		k.t.Fatal(err)
	}
	return entries
}

func (k *kernel) elements(store ds.Datastore) []heldElem {
	k.t.Helper()
	entries := k.entries(store, kernelElems)
	out := make([]heldElem, 0, len(entries))
	for _, e := range entries {
		el, err := kernelElem(e)
		if err != nil {
			k.refuse("the element at %s does not decode: %v", e.Key, err)
			continue
		}
		out = append(out, el)
	}
	return out
}

func (k *kernel) at(r *Datastore, key string) []string {
	k.t.Helper()
	var out []string
	for _, e := range k.elements(r.store) {
		if e.key == key {
			out = append(out, e.value)
		}
	}
	slices.Sort(out)
	return out
}

type sight struct {
	name    string
	held    map[string]bool
	context heldContext
	merged  string
}

// look checks what r answers against what it holds. keyOf is the key each
// value written was put at.
func (k *kernel) look(name string, r *Datastore, keyOf map[string]string) sight {
	k.t.Helper()
	c := k.context(r.store)
	s := sight{name: name, held: map[string]bool{}, context: c, merged: c.String()}
	best := map[string]heldElem{}
	for _, e := range k.elements(r.store) {
		put, ok := keyOf[e.value]
		switch {
		case !ok:
			k.refuse("%s holds %q, which no replica put", name, e.value)
			continue
		case put != e.key:
			k.refuse("%s holds %s at %s, where it was put at %s", name, e.value, e.key, put)
			continue
		}
		s.held[e.value] = true
		if b, ok := best[e.key]; !ok || e.priority > b.priority || (e.priority == b.priority && e.value > b.value) {
			best[e.key] = e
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

// removed leaves out a wrong clock's removals and values, which hurt only their
// writer.
func (k *kernel) removed(f *propFleet, sights map[int]sight) {
	k.t.Helper()
	now := f.now()
	for _, rm := range f.rems {
		if rm.byWrong || !now.Add(kernelEdge).Before(rm.at.Add(rm.ttl)) {
			continue
		}
		for _, i := range f.correct() {
			if !sights[i].context.covers(rm.dot) {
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

// A fate is what the record says became of a value by the quiesce.
type fate struct {
	key     string
	removed bool
	free    bool
}

// expiryEdge is the expiry times, from and to, that one replica may have passed
// while another has not yet.
type expiryEdge struct{ from, to uint64 }

func (e expiryEdge) near(expires uint64) bool { return e.from <= expires && expires <= e.to }

var nothingExpires = expiryEdge{from: math.MaxUint64}

func (k *kernel) converged(f *propFleet, when string) {
	k.t.Helper()
	correct := f.correct()
	if len(correct) == 0 {
		return
	}
	var names []string
	var rs []*Datastore
	for _, i := range correct {
		if k.rejoining(f.reps[i].r.store) {
			k.refuse("%s: r%d is still rejoining", when, i)
		}
		names = append(names, fmt.Sprintf("r%d", i))
		rs = append(rs, f.reps[i].r)
	}
	fates := map[string]fate{}
	for _, p := range f.puts {
		fa := fate{key: p.key, free: p.fragile || p.byWrong}
		for _, rm := range f.rems {
			for _, q := range rm.removes {
				if q != p {
					continue
				}
				if rm.fragile || rm.byWrong || rm.mayReturn[p] {
					fa.free = true
				} else {
					fa.removed = true
				}
			}
		}
		fates[p.value] = fa
	}
	k.quiesced(when, names, rs, k.edge(f), fates)
}

// edge is the expiries correct replicas may judge differently at the fleet's
// time. A record is forgotten a margin past its expiry, by each replica's clock,
// and those are within kernelEdge of the fleet's: whatever is forgotten within
// kernelEdge of it may be gone on one and not yet on another.
func (k *kernel) edge(f *propFleet) expiryEdge {
	now := uint64(f.now().UnixMilli())
	w := uint64(kernelEdge.Milliseconds())
	margin := uint64(simMargin.Milliseconds())
	return expiryEdge{from: now - w - margin, to: now + w - margin}
}

func (k *kernel) quiesced(when string, names []string, rs []*Datastore, edge expiryEdge, fates map[string]fate) {
	k.t.Helper()
	want := k.state(rs[0], edge)
	for i, r := range rs[1:] {
		if got := k.state(r, edge); got != want {
			k.refuse("%s: %s diverged from %s:\n--- %s\n%s\n--- %s\n%s", when, names[i+1], names[0], names[0], want, names[i+1], got)
		}
	}
	live := map[string]bool{}
	for _, e := range k.elements(rs[0].store) {
		live[e.value] = true
	}
	for _, v := range slices.Sorted(maps.Keys(fates)) {
		fa := fates[v]
		switch {
		case fa.removed && live[v]:
			k.refuse("%s: %s=%s was removed and is live on every correct replica", when, fa.key, v)
		case !fa.removed && !fa.free && !live[v]:
			k.refuse("%s: %s=%s was never removed and is lost", when, fa.key, v)
		}
	}
}

// nothingPending applies to a replica that has merged everything there is:
// every element that still exists has been merged, so a removal waits only for
// one nobody holds, and only until every replica has forgotten it.
func (k *kernel) nothingPending(when, name string, r *Datastore, edge expiryEdge) {
	k.t.Helper()
	for _, e := range k.entries(r.store, kernelPending) {
		rm, err := kernelRemoval(e)
		if err != nil {
			k.refuse("the pending removal at %s does not decode: %v", e.Key, err)
			continue
		}
		if rm.expires < edge.from {
			k.refuse("%s: %s keeps the removal of %s %s pending, expiring at %d", when, name, rm.key, rm.dot, rm.expires)
		}
	}
}

// drained refuses a parent of the wrong clock's replica only once it expired
// unmerged: that replica's block is refused as ahead of time until its clock
// reaches it, by when its parents may be purged.
func (k *kernel) drained(f *propFleet, when string) {
	k.t.Helper()
	edge := k.edge(f)
	seen := k.seen(f)
	for _, i := range f.correct() {
		name := fmt.Sprintf("r%d", i)
		r := f.reps[i].r
		k.nothingPending(when, name, r, edge)
		if n := k.blocks(r.store); n > seen+1 {
			k.refuse("%s: %s keeps %d blocks for %d incarnations", when, name, n, seen)
		}
		c := k.context(r.store)
		for _, e := range k.entries(r.store, kernelMissing) {
			p, err := kernelParent(e)
			if err != nil {
				k.refuse("the awaited parent at %s does not decode: %v", e.Key, err)
				continue
			}
			if !f.wrongAuthor(p.dot) || (p.expires < edge.from && !c.covers(p.dot)) {
				k.refuse("%s: %s still waits for the parent %s, expiring at %d", when, name, p.dot, p.expires)
			}
		}
	}
}

// seen is how many incarnations the run's record saw within the longest T and
// two margins, or holds live now.
func (k *kernel) seen(f *propFleet) int {
	longest := simRetention
	if f.tvaries {
		longest = 4 * simRetention
	}
	since := f.now().Add(-(longest + 2*simMargin))
	incs := map[string]bool{}
	for inc, last := range f.incLast {
		if last.After(since) {
			incs[inc] = true
		}
	}
	for _, i := range f.live() {
		incs[f.reps[i].incarnation()] = true
	}
	return len(incs)
}

func (k *kernel) blocks(store ds.Datastore) int {
	k.t.Helper()
	n := 0
	for _, e := range k.entries(store, kernelBlocks) {
		if strings.HasPrefix(e.Key, kernelBlocks+"/") {
			n++
		}
	}
	return n
}

// state leaves out the pending removals and context entries edge holds near
// expiry.
func (k *kernel) state(r *Datastore, edge expiryEdge) string {
	k.t.Helper()
	var lines []string
	for _, e := range k.entries(r.store, kernelElems) {
		lines = append(lines, fmt.Sprintf("elem %s=%x", strings.TrimPrefix(e.Key, kernelElems), e.Value))
	}
	for _, e := range k.entries(r.store, kernelPending) {
		rm, err := kernelRemoval(e)
		if err != nil {
			k.refuse("the pending removal at %s does not decode: %v", e.Key, err)
			continue
		}
		if !edge.near(rm.expires) {
			lines = append(lines, fmt.Sprintf("pending %s=%x", strings.TrimPrefix(e.Key, kernelPending), e.Value))
		}
	}
	for _, e := range k.entries(r.store, kernelAnswers) {
		lines = append(lines, fmt.Sprintf("answer %s=%x", strings.TrimPrefix(e.Key, kernelAnswers), e.Value))
	}
	sort.Strings(lines)
	var entries []string
	for rep, en := range k.context(r.store) {
		if !edge.near(en.expires) {
			entries = append(entries, fmt.Sprintf("entry %x %v changed %d expires %d", rep, en.spans, en.changed, en.expires))
		}
	}
	slices.Sort(entries)
	var heads []string
	for _, e := range k.entries(r.store, kernelHeads) {
		heads = append(heads, strings.TrimPrefix(e.Key, kernelHeads+"/"))
	}
	slices.Sort(heads)
	lines = append(append(lines, entries...), "heads "+strings.Join(heads, " "))
	return strings.Join(lines, "\n")
}

// kernelRefusal keeps the first thing the kernel refused rather than failing on
// it.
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
// with /k0 and /k1 put on two of them.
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
	want := f.kernel.context(f.reps[0].r.store).String()
	for _, i := range f.live() {
		require.False(t, f.kernel.rejoining(f.reps[i].r.store), "r%d is still rejoining", i)
		require.Equal(t, want, f.kernel.context(f.reps[i].r.store).String(), "r%d has not merged what r0 has", i)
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

func entryBytes(fields ...uint64) []byte {
	var b []byte
	for _, v := range fields {
		b = binary.AppendUvarint(b, v)
	}
	return b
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

	r.said = ""
	storeDelete(t, b, b.set.elemKey("/k0", dot{replica: "x", counter: 1}))
	k0 := f.putOf("/k0")
	storePut(t, b, b.set.elemKey("/k1", dot{replica: "x", counter: 1}), encodeMarker(element{priority: 1, value: []byte(k0.value)}))
	f.observe()
	require.Contains(t, r.said, "r1 holds "+k0.value+" at /k1, where it was put at /k0")

	r.said = ""
	storeDelete(t, b, b.set.elemKey("/k1", dot{replica: "x", counter: 1}))
	storePut(t, b, ds.RawKey(kernelElems+"/k!/r.1"), encodeMarker(element{priority: 1, value: []byte(k0.value)}))
	f.observe()
	require.Contains(t, r.said, "the element at "+kernelElems+"/k!/r.1 does not decode")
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
		require.True(t, f.kernel.context(f.reps[i].r.store).covers(rm.dot), "r%d has not merged the removal", i)
	}
	b := f.reps[1].r
	storePut(t, b, b.set.elemKey(p.key, p.dot), encodeMarker(element{priority: 1, value: []byte(p.value)}))
	storePut(t, b, b.set.valueKey(p.key), []byte(p.value))
	f.observe()
	require.Contains(t, r.said, "r1 has merged the removal "+rm.dot.String()+" of /k0 and still holds "+p.value)

	// A span is (lo, hi]: a removal at a span's lo, or past its hi, is not
	// merged and holds nothing yet.
	r.said = ""
	spans := f.kernel.context(b.store)[rm.dot.replica].spans
	first, last := spans[0].lo, spans[len(spans)-1].hi
	was := rm.dot
	rm.dot.counter = last + 1
	f.observe()
	require.Empty(t, r.said)
	rm.dot.counter = first
	f.observe()
	require.Empty(t, r.said)
	rm.dot.counter = first + 1
	f.observe()
	require.Contains(t, r.said, "r1 has merged the removal "+rm.dot.String()+" of /k0 and still holds "+p.value)
	r.said = ""
	rm.dot = was

	// The context is what the store holds: an entry its store lost is not
	// merged, and a span past a gap is.
	entry := b.vectorKey(rm.dot.replica)
	held, err := b.store.Get(context.Background(), entry)
	require.NoError(t, err)
	storeDelete(t, b, entry)
	f.observe()
	require.Empty(t, r.said)
	storePut(t, b, entry, entryBytes(0, 0, 0, 0))
	storePut(t, b, b.cloudKey(rm.dot.replica, last), binary.AppendUvarint(nil, first))
	f.observe()
	require.Contains(t, r.said, "r1 has merged the removal "+rm.dot.String()+" of /k0 and still holds "+p.value)
	r.said = ""
	storeDelete(t, b, b.cloudKey(rm.dot.replica, last))
	storePut(t, b, entry, held)

	r.said = ""
	storePut(t, b, ds.RawKey(kernelVector+"/r!"), nil)
	f.observe()
	require.Contains(t, r.said, "the context entry at "+kernelVector+"/r! does not decode")
	storeDelete(t, b, ds.RawKey(kernelVector+"/r!"))

	r.said = ""
	storePut(t, b, b.cloudKey(rm.dot.replica, last+5), nil)
	f.observe()
	require.Contains(t, r.said, "the context span at "+b.cloudKey(rm.dot.replica, last+5).String()+" does not decode")
	storeDelete(t, b, b.cloudKey(rm.dot.replica, last+5))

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

	// A pending removal on one replica alone diverges, but where it expires
	// near the fleet's clock, which one replica may have passed and not another.
	c := f.reps[2].r
	at := uint64(f.now().UnixMilli())
	pending := c.set.pendingKey("/k1", dot{replica: "x", counter: 1})
	storePut(t, c, pending, encodeStamps(at, uint64(simRetention.Milliseconds())))
	f.kernel.converged(f, "now")
	require.Contains(t, r.said, "now: r2 diverged from r0")

	r.said = ""
	storePut(t, c, pending, encodeStamps(at-uint64(simMargin.Milliseconds()), 0))
	f.kernel.converged(f, "now")
	require.Empty(t, r.said)
	storeDelete(t, c, pending)

	// So does a context entry, read from the store.
	rep := f.putOf("/k1").dot.replica
	entry := c.vectorKey(rep)
	held, err := c.store.Get(context.Background(), entry)
	require.NoError(t, err)
	stamps, _, err := kernelVarints(held, 4)
	require.NoError(t, err)
	storePut(t, c, entry, entryBytes(stamps[0], stamps[1], stamps[2], stamps[3]+1))
	f.kernel.converged(f, "now")
	require.Contains(t, r.said, "now: r2 diverged from r0")
	r.said = ""
	storePut(t, c, entry, held)

	storePut(t, c, ds.RawKey(kernelRejoin), binary.AppendUvarint(nil, 1))
	f.kernel.converged(f, "now")
	require.Contains(t, r.said, "now: r2 is still rejoining")
	r.said = ""
	storeDelete(t, c, ds.RawKey(kernelRejoin))

	p := f.putOf("/k1")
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

func TestTheKernelRefusesARemovalLeftPending(t *testing.T) {
	f, r := kernelUnder(t)
	a := f.reps[0].r
	f.kernel.nothingPending("now", "r0", a, nothingExpires)
	require.Empty(t, r.said)

	d := dot{replica: "x", counter: 3}
	storePut(t, a, a.set.pendingKey("/k1", d), encodeStamps(1, 2))
	f.kernel.nothingPending("now", "r0", a, nothingExpires)
	require.Contains(t, r.said, "now: r0 keeps the removal of /k1 "+d.String()+" pending, expiring at 3")

	r.said = ""
	storePut(t, a, a.set.pendingKey("/k1", d), append(encodeStamps(1, 2), 'x'))
	f.kernel.nothingPending("now", "r0", a, nothingExpires)
	require.Contains(t, r.said, "the pending removal at "+a.set.pendingKey("/k1", d).String()+" does not decode")
	storeDelete(t, a, a.set.pendingKey("/k1", d))

	// Where records expire, a removal of what nobody holds waits until every
	// replica has forgotten it, and no longer.
	r.said = ""
	f.advance(3 * simRetention)
	require.Empty(t, r.said)
	storePut(t, a, a.set.pendingKey("/k1", d), encodeStamps(1, 2))
	edge := f.kernel.edge(f)
	f.kernel.nothingPending("now", "r0", a, edge)
	require.Contains(t, r.said, "now: r0 keeps the removal of /k1 "+d.String()+" pending, expiring at 3")

	r.said = ""
	storePut(t, a, a.set.pendingKey("/k1", d), encodeStamps(edge.from, 0))
	f.kernel.nothingPending("now", "r0", a, edge)
	require.Empty(t, r.said)

	storePut(t, a, a.set.pendingKey("/k1", d), encodeStamps(edge.from-1, 0))
	f.kernel.nothingPending("now", "r0", a, edge)
	require.Contains(t, r.said, fmt.Sprintf("now: r0 keeps the removal of /k1 %s pending, expiring at %d", d, edge.from-1))
}

func TestTheKernelRefusesAReplicaThatKeepsTooManyBlocks(t *testing.T) {
	f, r := kernelUnder(t)
	f.kernel.drained(f, "now")
	require.Empty(t, r.said)

	b := f.reps[1].r
	seen := f.kernel.seen(f)
	require.Equal(t, 3, seen)
	for n := f.kernel.blocks(b.store); n <= seen; n++ {
		storePut(t, b, ds.RawKey(fmt.Sprintf("%s/x%d", kernelBlocks, n)), nil)
	}
	f.kernel.drained(f, "now")
	require.Empty(t, r.said)

	storePut(t, b, ds.RawKey(kernelBlocks+"/one-too-many"), nil)
	f.kernel.drained(f, "now")
	require.Contains(t, r.said, fmt.Sprintf("now: r1 keeps %d blocks for %d incarnations", seen+2, seen))
}

func TestTheKernelRefusesAReplicaStillWaitingForAParent(t *testing.T) {
	f, r := kernelUnder(t)
	f.advance(3 * simRetention)
	f.settle()
	f.compactAll()
	f.settle()
	require.Empty(t, r.said)
	f.kernel.drained(f, "now")
	require.Empty(t, r.said)

	// The wrong clock's parents are waited for within their time, and no others.
	f.wrong, f.wrongName = 2, "w"
	edge := f.kernel.edge(f)
	a := f.reps[0].r
	wrong := dot{replica: "w0123456789abcdef", counter: 4}
	storePut(t, a, a.missingKey(wrong), append(encodeStamps(edge.from, 0), "cid"...))
	f.kernel.drained(f, "now")
	require.Empty(t, r.said)

	storePut(t, a, a.missingKey(wrong), append(encodeStamps(edge.from-1, 0), "cid"...))
	f.kernel.drained(f, "now")
	require.Contains(t, r.said, fmt.Sprintf("now: r0 still waits for the parent %s, expiring at %d", wrong, edge.from-1))

	r.said = ""
	storePut(t, a, a.missingKey(wrong), encodeStamps(edge.from, 0))
	f.kernel.drained(f, "now")
	require.Contains(t, r.said, "the awaited parent at "+a.missingKey(wrong).String()+" does not decode")

	r.said = ""
	storeDelete(t, a, a.missingKey(wrong))
	right := dot{replica: "x", counter: 4}
	storePut(t, a, a.missingKey(right), append(encodeStamps(edge.to, 0), "cid"...))
	f.kernel.drained(f, "now")
	require.Contains(t, r.said, fmt.Sprintf("now: r0 still waits for the parent %s, expiring at %d", right, edge.to))
}
