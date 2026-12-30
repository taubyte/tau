package primitives

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/raft"
	primitivesclient "github.com/taubyte/tau/services/primitives/client"
)

// fault is what raft does with one entry it is handed.
type fault int

const (
	// confirmed commits, and the writer is told so.
	confirmed fault = iota
	// refused is never taken (ErrNotLeader), and leadership moves.
	refused
	// landsLate is taken, the leader loses leadership before it is confirmed, and
	// the next leader commits it.
	landsLate
	// lost is taken, the leader loses leadership, and the next leader never had it.
	lost
	// slow is taken and not confirmed in time, and the leader keeps leading: it
	// commits behind the next entry this leader commits.
	slow
)

// faults decides what happens to each entry, in the order they are handed in.
type faults interface {
	next() fault
}

// script is faults a test spells out, then confirmed.
type script struct{ left []fault }

func (s *script) next() fault {
	if len(s.left) == 0 {
		return confirmed
	}
	f := s.left[0]
	s.left = s.left[1:]
	return f
}

// dice is faults at random, seeded so a failing run repeats.
type dice struct{ r *rand.Rand }

func (d dice) next() fault {
	switch n := d.r.IntN(100); {
	case n < 50:
		return confirmed
	case n < 60:
		return refused
	case n < 75:
		return landsLate
	case n < 85:
		return lost
	default:
		return slow
	}
}

// taken is an entry raft took and has not confirmed.
type taken struct {
	ops     []raft.BatchOp
	term    uint64
	commits bool
}

// lagging is a raft group as an append sees it across elections, keeping what
// pkg/raft and etcd raft promise and nothing more: a refused entry was never taken;
// entries commit in the order taken, so a commit applies every earlier entry of its
// term first; a new term's barrier waits for that term's first commit, which
// applies every earlier-term entry that will ever commit and ends the rest; within a
// term a barrier answers only what is committed, so an unconfirmed entry of that
// term can commit after it.
type lagging struct {
	*fakeCluster

	// applies is where an entry goes once it commits: the mock, unless a test watches
	// what commits.
	applies applier

	mu      sync.Mutex
	faults  faults
	term    uint64
	pending []taken
}

// applier takes a committed entry.
type applier interface {
	Batch(ops []raft.BatchOp, timeout time.Duration) error
}

func newLagging(f faults) *lagging {
	c := newCluster()
	return &lagging{fakeCluster: c, applies: c.MockCluster, faults: f}
}

func (l *lagging) setFaults(f faults) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.faults = f
}

func (l *lagging) termNow() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.term
}

func (l *lagging) Batch(ops []raft.BatchOp, timeout time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	f := l.faults.next()
	if f == refused {
		l.term++
		return raft.ErrNotLeader
	}
	l.settleEarlierTerms()

	switch f {
	case slow:
		l.pending = append(l.pending, taken{ops: ops, term: l.term, commits: true})
		return raft.ErrApplyTimeout
	case landsLate, lost:
		l.pending = append(l.pending, taken{ops: ops, term: l.term, commits: f == landsLate})
		l.term++
		return raft.ErrLeadershipLost
	}

	for _, e := range l.pending {
		l.apply(e.ops)
	}
	l.pending = nil
	l.apply(ops)
	return nil
}

func (l *lagging) Barrier(time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.settleEarlierTerms()
	return nil
}

// settleEarlierTerms is a term's first commit: what earlier leaders took either
// commits now or never does.
func (l *lagging) settleEarlierTerms() {
	kept := l.pending[:0]
	for _, e := range l.pending {
		switch {
		case e.term == l.term:
			kept = append(kept, e)
		case e.commits:
			l.apply(e.ops)
		}
	}
	l.pending = kept
}

// apply commits ops, which cannot be refused.
func (l *lagging) apply(ops []raft.BatchOp) { l.applies.Batch(ops, time.Second) }

// replica is another primitives node on the same raft group and record store: where
// a retry lands once leadership has moved.
func replica(t *testing.T, h *harness) *harness {
	t.Helper()
	return startingIn(t, newNetwork(t), h.cluster, withRecords(h.stores.open), withClock(h.clock.now))
}

func auditSpec() Spec {
	return Spec{Project: projectID, Environment: "prod", Type: logType, Name: auditID}
}

func TestAnAppendRepeatedWithItsIDIsStoredOnce(t *testing.T) {
	tier := starting(t).Answers()
	ctx := t.Context()
	audit := grantFor(auditID)

	first, err := tier.Append(ctx, audit, "order-1", []byte("created"))
	require.NoError(t, err)
	again, err := tier.Append(ctx, audit, "order-1", []byte("created"))
	require.NoError(t, err)
	require.Equal(t, first, again, "a repeat answers where the first landed")

	next, err := tier.Append(ctx, audit, "order-2", []byte("paid"))
	require.NoError(t, err)
	require.NotEqual(t, first, next)

	read, err := tier.Read(ctx, audit, "", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"created", "paid"}, payloads(read))
}

func TestAnAppendWithNoIDIsRefused(t *testing.T) {
	tier := starting(t).Answers()

	_, err := tier.Append(t.Context(), grantFor(auditID), " ", []byte("anonymous"))
	require.ErrorIs(t, err, ErrNoRecordID)
}

func TestAnAppendThatLandsUnderTheNextLeaderIsFoundByItsRetry(t *testing.T) {
	cluster := newLagging(&script{})
	h := startingOn(t, cluster)
	ctx := t.Context()
	audit := grantFor(auditID)

	_, err := h.Answers().Append(ctx, audit, "a", []byte("a"))
	require.NoError(t, err)

	cluster.setFaults(&script{left: []fault{landsLate}})
	_, err = h.Answers().Append(ctx, audit, "b", []byte("b"))
	require.ErrorIs(t, err, ErrUncertain)

	// The retry reaches the node leading now, which never saw the first attempt.
	cursor, err := replica(t, h).Answers().Append(ctx, audit, "b", []byte("b"))
	require.NoError(t, err)
	require.Equal(t, encodeCursor(1), cursor, "the retry answers where the first attempt landed")

	read, err := h.Answers().Read(ctx, audit, "", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, payloads(read), "the record is there once, and readable")
	require.Equal(t, cursor, read[1].Cursor)
}

func TestAnAppendTheNextLeaderNeverHadIsAppendedByItsRetry(t *testing.T) {
	cluster := newLagging(&script{left: []fault{lost}})
	h := startingOn(t, cluster)
	ctx := t.Context()
	audit := grantFor(auditID)

	_, err := h.Answers().Append(ctx, audit, "a", []byte("a"))
	require.ErrorIs(t, err, ErrUncertain)

	h.clock.advance(time.Second)
	cursor, err := replica(t, h).Answers().Append(ctx, audit, "a", []byte("a"))
	require.NoError(t, err)
	require.Equal(t, encodeCursor(0), cursor)

	read, err := h.Answers().Read(ctx, audit, "", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, payloads(read))

	// The lost attempt's bytes are left behind as garbage: nothing points at them,
	// and taking them back could have emptied a position its entry published.
	require.Len(t, h.stored(t, auditID), 2)
}

func TestAnUnconfirmedAppendOnTheSameLeaderIsSettledBeforeTheNextOne(t *testing.T) {
	cluster := newLagging(&script{})
	h := startingOn(t, cluster)
	ctx := t.Context()
	audit := grantFor(auditID)

	_, err := h.Answers().Append(ctx, audit, "a", []byte("a"))
	require.NoError(t, err)

	cluster.setFaults(&script{left: []fault{slow}})
	_, err = h.Answers().Append(ctx, audit, "b", []byte("b"))
	require.ErrorIs(t, err, ErrUncertain)

	// A barrier would read the head before "b" commits, and "c" would take its
	// position and overwrite it when both commit.
	c, err := h.Answers().Append(ctx, audit, "c", []byte("c"))
	require.NoError(t, err)
	require.Equal(t, encodeCursor(2), c)

	b, err := h.Answers().Append(ctx, audit, "b", []byte("b"))
	require.NoError(t, err)
	require.Equal(t, encodeCursor(1), b, "the retry finds the append that committed behind the settle")

	read, err := h.Answers().Read(ctx, audit, "", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, payloads(read))
}

func TestASettleThatCannotCommitIsARetry(t *testing.T) {
	cluster := newLagging(&script{left: []fault{slow, slow}})
	h := startingOn(t, cluster)
	ctx := t.Context()
	audit := grantFor(auditID)

	_, err := h.Answers().Append(ctx, audit, "a", []byte("a"))
	require.ErrorIs(t, err, ErrUncertain)

	// The settle itself is not confirmed, so nothing is appended and the next
	// attempt settles again.
	_, err = h.Answers().Append(ctx, audit, "b", []byte("b"))
	require.ErrorContains(t, err, "settling the log")
	require.ErrorIs(t, err, ErrUncertain)
	require.True(t, primitivesclient.Writes{}.Again(err), "in this process as on the wire, it is a retry")

	cluster.setFaults(&script{left: []fault{refused}})
	_, err = h.Answers().Append(ctx, audit, "b", []byte("b"))
	require.ErrorIs(t, err, wasmtier.ErrNotWritable, "a settle refused names who may write")

	cursor, err := h.Answers().Append(ctx, audit, "b", []byte("b"))
	require.NoError(t, err)
	require.Equal(t, encodeCursor(1), cursor)

	read, err := h.Answers().Read(ctx, audit, "", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, payloads(read))
}

// deposed is a leader whose barrier finds it no longer leads.
type deposed struct{ *fakeCluster }

func (deposed) Barrier(time.Duration) error { return raft.ErrNotLeader }

func TestAnAppendWhoseBarrierFindsTheLeadGoneNamesWhoMayWrite(t *testing.T) {
	h := startingOn(t, deposed{newCluster()})

	_, err := h.Local().Append(t.Context(), grantFor(auditID), "a", []byte("a"))
	require.ErrorIs(t, err, wasmtier.ErrNotWritable)
	require.ErrorIs(t, err, ErrNotLeading)
	require.True(t, primitivesclient.Writes{}.Again(err))
}

func TestAnIDAnswersOnlyWhileItsRecordHoldsThePosition(t *testing.T) {
	h := starting(t)
	ctx := t.Context()
	audit := grantFor(auditID)
	prefix := auditSpec().Prefix()

	_, err := h.Answers().Append(ctx, audit, "a", []byte("a"))
	require.NoError(t, err)

	// The position names another id, and an id key that is not a position names
	// nothing: either way the id is not held, and its append lands again.
	name, _ := occupantOf(mustGet(t, h.cluster, atKey(prefix, 0)))
	require.NoError(t, h.cluster.Set(atKey(prefix, 0), occupant(name, "z"), time.Second))
	again, err := h.Answers().Append(ctx, audit, "a", []byte("a"))
	require.NoError(t, err)
	require.Equal(t, encodeCursor(1), again)

	require.NoError(t, h.cluster.Set(idKey(prefix, idSegment("a")), []byte("not a position"), time.Second))
	_, held := placed(h.cluster, prefix, "a")
	require.False(t, held)

	require.NoError(t, h.cluster.Set(idKey(prefix, idSegment("a")), []byte("7"), time.Second))
	_, held = placed(h.cluster, prefix, "a")
	require.False(t, held, "a position nothing occupies holds no id")
}

func TestAnIDIsKeyedAsOneFixedSegment(t *testing.T) {
	for _, id := range []string{"a", "A", "a/b", "", "a very long id that a caller picked for itself"} {
		segment := idSegment(id)
		require.Len(t, segment, 32)
		require.NotContains(t, segment, "/")
		require.Regexp(t, "^[0-9a-f]+$", segment)
	}
	require.NotEqual(t, idSegment("a"), idSegment("A"), "an id is the caller's, compared exactly")
}

func TestRetentionForgetsTheIDsOfWhatItDrops(t *testing.T) {
	h := starting(t)
	tier := h.Answers()
	ctx := t.Context()
	traces := grantFor(tracesID)
	prefix := Spec{Project: projectID, Environment: "prod", Type: logType, Name: tracesID}.Prefix()

	for _, line := range []string{"one", "two", "three"} {
		_, err := tier.Append(ctx, traces, line, []byte(line))
		require.NoError(t, err)
	}
	h.clock.advance(2 * time.Hour)
	h.pass(t)

	ids, err := h.cluster.Keys(prefix + "/ids/")
	require.NoError(t, err)
	require.Equal(t, []string{idKey(prefix, idSegment("three"))}, ids,
		"an id is remembered for as long as its record is held")

	// What retention dropped is gone, so its id appends anew.
	cursor, err := tier.Append(ctx, traces, "one", []byte("one"))
	require.NoError(t, err)
	require.Equal(t, encodeCursor(3), cursor)
}

// The history check: appends retried with their ids through every fault raft can
// produce, across leaders. Every acknowledged append is in the log exactly once, at
// the position it was told; nothing is in it twice; and the log has no hole.
func TestEveryAcknowledgedAppendIsInTheLogOnce(t *testing.T) {
	for seed := uint64(1); seed <= 4; seed++ {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			roll := rand.New(rand.NewPCG(seed, seed))
			cluster := newLagging(dice{r: rand.New(rand.NewPCG(seed, ^seed))})
			first := startingOn(t, cluster)
			nodes := []*harness{first, replica(t, first), replica(t, first)}
			ctx := t.Context()
			audit := grantFor(auditID)

			acked := map[string]string{}
			at := nodes[0]
			for i := range 150 {
				id := "r" + strconv.Itoa(i)
				for range 12 {
					term := cluster.termNow()
					cursor, err := at.Local().Append(ctx, audit, id, []byte(id))
					if cluster.termNow() != term {
						at = nodes[roll.IntN(len(nodes))]
					}
					if err == nil {
						acked[id] = cursor
						break
					}
					// Some callers give up on an answer that it may have landed.
					if roll.IntN(5) == 0 {
						break
					}
				}
			}

			cluster.setFaults(&script{})
			_, err := at.Answers().Append(ctx, audit, "last", []byte("last"))
			require.NoError(t, err)

			head, err := headOf(cluster, auditSpec().Prefix())
			require.NoError(t, err)
			var log []wasmtier.Record
			for after := ""; ; {
				page, err := first.Answers().Read(ctx, audit, after, 0)
				require.NoError(t, err)
				log = append(log, page...)
				if len(page) < maxPage {
					break
				}
				after = page[len(page)-1].Cursor
			}
			require.Len(t, log, int(head), "a position below the head with no record is a hole")

			seen := map[string]string{}
			for _, r := range log {
				id := string(r.Data)
				_, twice := seen[id]
				require.False(t, twice, "%s is in the log twice", id)
				seen[id] = r.Cursor
			}
			for id, cursor := range acked {
				require.Equal(t, cursor, seen[id], "%s was acknowledged at %s", id, cursor)
			}
			t.Logf("%d acknowledged, %d records, term %d", len(acked), len(log), cluster.termNow())
		})
	}
}

func mustGet(t *testing.T, cluster raft.Cluster, key string) []byte {
	t.Helper()
	value, held := cluster.Get(key)
	require.True(t, held, "%s is not held", key)
	return value
}
