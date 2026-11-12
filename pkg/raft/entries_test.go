package raft

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	ds "github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
)

// recorded is an Entries that keeps what it was handed, in order, and refuses
// the entries it is told to. Its mark is how many it applied.
type recorded struct {
	mu       sync.Mutex
	got      [][]byte
	refuses  []byte
	restored []byte
}

var errRefused = errors.New("entries: refused")

func (r *recorded) Apply(_ context.Context, entry []byte) error {
	if r.refuses != nil && string(entry) == string(r.refuses) {
		return errRefused
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, slices.Clone(entry))
	return nil
}

func (r *recorded) Mark() ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return []byte(strconv.Itoa(len(r.got))), nil
}

func (r *recorded) Restored(mark []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.restored = slices.Clone(mark)
	return nil
}

func (r *recorded) entries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.got))
	for i, e := range r.got {
		out[i] = string(e)
	}
	return out
}

func entryCommand(t *testing.T, entry string) []byte {
	t.Helper()
	cmd, err := encodeCommand(Command{Type: CommandEntry, Entry: []byte(entry)})
	require.NoError(t, err)
	return cmd
}

func TestAnEntryRoundTripsThroughTheCodec(t *testing.T) {
	cmd, err := decodeCommand(entryCommand(t, "a musql entry"))
	require.NoError(t, err)
	require.Equal(t, CommandEntry, cmd.Type)
	require.Equal(t, []byte("a musql entry"), cmd.Entry)
}

func TestEntriesAreHandedOverInLogOrderWithTheirErrors(t *testing.T) {
	rec := &recorded{refuses: []byte("bad")}
	fsm := newKVFSM(t.Context(), dssync.MutexWrap(ds.NewMapDatastore()), "/raft/entries", rec)
	for i, e := range []string{"one", "two", "three"} {
		require.NoError(t, fsm.Apply(uint64(i+1), entryCommand(t, e)).Error)
	}
	require.Equal(t, []string{"one", "two", "three"}, rec.entries())
	require.ErrorIs(t, fsm.Apply(4, entryCommand(t, "bad")).Error, errRefused, "what Entries refuses is the entry's answer")
}

func TestASnapshotCarriesHowFarItsEntriesHadGot(t *testing.T) {
	store := func() ds.Batching { return dssync.MutexWrap(ds.NewMapDatastore()) }
	from := &recorded{}
	fsm := newKVFSM(t.Context(), store(), "/raft/entries", from)
	for i, e := range []string{"one", "two"} {
		require.NoError(t, fsm.Apply(uint64(i+1), entryCommand(t, e)).Error)
	}
	snap, err := fsm.Snapshot()
	require.NoError(t, err)

	to := &recorded{}
	require.NoError(t, newKVFSM(t.Context(), store(), "/raft/entries", to).Restore(snap))
	require.Equal(t, "2", string(to.restored), "the restored member was not told how far the snapshot's entries had got")
	require.Empty(t, to.entries(), "a snapshot replays no entries")

	plain, err := newKVFSM(t.Context(), store(), "/raft/entries", nil).Snapshot()
	require.NoError(t, err)
	unmarked := &recorded{}
	require.NoError(t, newKVFSM(t.Context(), store(), "/raft/entries", unmarked).Restore(plain))
	require.Nil(t, unmarked.restored, "a snapshot without a mark handed one over")
}

func TestAnEntryForAGroupWithoutEntriesIsRefused(t *testing.T) {
	fsm := newKVFSM(t.Context(), dssync.MutexWrap(ds.NewMapDatastore()), "/raft/entries", nil)
	require.ErrorIs(t, fsm.Apply(1, entryCommand(t, "one")).Error, ErrNoEntries)
}

func TestProposeReturnsOnceTheEntryIsAppliedHere(t *testing.T) {
	mn := peertest.Net(t)
	rec := &recorded{refuses: []byte("bad")}
	cluster, err := New(newMockNode(t, mn), "entries-single", append(testOptions(), WithEntries(rec))...)
	require.NoError(t, err)
	t.Cleanup(func() { cluster.Close() })
	waitLeader(t, cluster, 5*time.Second)
	require.Eventually(t, cluster.Settled, 5*time.Second, 10*time.Millisecond, "a lone leader never applied an entry of its own term")

	require.NoError(t, cluster.Propose([]byte("one"), time.Second))
	require.Equal(t, []string{"one"}, rec.entries(), "Propose returned before the entry was applied here")
	require.ErrorIs(t, cluster.Propose([]byte("bad"), time.Second), errRefused)

	plain, err := New(newMockNode(t, mn), "entries-none", testOptions()...)
	require.NoError(t, err)
	t.Cleanup(func() { plain.Close() })
	waitLeader(t, plain, 5*time.Second)
	require.ErrorIs(t, plain.Propose([]byte("one"), time.Second), ErrNoEntries)
}

// Every member applies the same entries in the same order, the follower included,
// and only the leader takes a proposal.
func TestEveryMemberAppliesTheEntriesInLogOrder(t *testing.T) {
	mn := peertest.Net(t)
	const namespace = "entries-pair"
	recA, recB := &recorded{}, &recorded{}
	nodeA, nodeB := newMockNode(t, mn), newMockNode(t, mn)

	a, err := New(nodeA, namespace, WithTimeouts(testTimeoutConfig()), WithBootstrapTimeout(time.Second), WithEntries(recA))
	require.NoError(t, err)
	t.Cleanup(func() { a.Close() })
	waitLeader(t, a, 5*time.Second)

	require.NoError(t, mn.LinkAll())
	require.NoError(t, nodeB.Host().Connect(t.Context(), peer.AddrInfo{ID: nodeA.ID(), Addrs: nodeA.Host().Addrs()}))
	b, err := New(nodeB, namespace, WithTimeouts(testTimeoutConfig()), WithBootstrapTimeout(2*time.Second), WithEntries(recB))
	require.NoError(t, err)
	t.Cleanup(func() { b.Close() })
	require.Eventually(t, func() bool {
		members, err := a.Members()
		return err == nil && len(members) == 2
	}, 10*time.Second, 20*time.Millisecond, "b never joined a")

	var want []string
	for i := range 5 {
		e := fmt.Sprintf("entry-%d", i)
		require.NoError(t, onLeader(t, []Cluster{a, b}, func(l Cluster) error { return l.Propose([]byte(e), time.Second) }))
		want = append(want, e)
	}
	// A proposal retried after leadership moved may commit twice; musql's Apply
	// takes an entry it already has as a no-op, so only the order is compared.
	require.Eventually(t, func() bool {
		return slices.Equal(slices.Compact(recA.entries()), want) && slices.Equal(slices.Compact(recB.entries()), want)
	}, 10*time.Second, 20*time.Millisecond, "the members did not apply the same entries in order: a=%v b=%v", recA.entries(), recB.entries())

	follower, leader := a, b
	if a.IsLeader() {
		follower, leader = b, a
	}
	require.ErrorIs(t, follower.Propose([]byte("off the leader"), time.Second), ErrNotLeader)
	require.False(t, follower.Settled(), "a follower says it is settled")
	require.True(t, leader.Settled(), "a leader whose proposals were applied here is not settled")
	require.NoError(t, leader.Close())
	require.False(t, leader.Settled(), "a closed member says it is settled")
}

func TestAMockGroupAppliesWhatIsProposedToItsEntries(t *testing.T) {
	rec := &recorded{refuses: []byte("bad")}
	c, err := MockGroups{}.Group("mocked", WithEntries(rec))
	require.NoError(t, err)
	require.NoError(t, c.Propose([]byte("one"), time.Second))
	require.Equal(t, []string{"one"}, rec.entries(), "Propose returned before the entry was applied")
	require.ErrorIs(t, c.Propose([]byte("bad"), time.Second), errRefused)

	plain, err := MockGroups{}.Group("plain")
	require.NoError(t, err)
	require.ErrorIs(t, plain.Propose([]byte("one"), time.Second), ErrNoEntries)

	_, err = MockGroups{}.Group("refused", WithQuorumLossRecovery(0))
	require.Error(t, err, "an option that fails opened a group")
}
