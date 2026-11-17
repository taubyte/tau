package rendezvous

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

func fleet(n int) []Peer {
	ms := make([]Peer, n)
	for i := range ms {
		ms[i] = Peer{ID: fmt.Sprintf("12D3KooW%04d", i), Accepts: true}
	}
	return ms
}

func resources(n int) []string {
	rs := make([]string, n)
	for i := range rs {
		rs[i] = fmt.Sprintf("index/s%03d/bucket-%d", i%256, i)
	}
	return rs
}

func TestScoreIsInjectiveOverSeparators(t *testing.T) {
	// A 0x00 join scores these two pairs identically; length-delimiting does not.
	a := Score("a\x00b", "c")
	b := Score("a", "b\x00c")
	require.NotEqual(t, a, b, "length delimiting is what makes the two inputs distinct")

	// And it is a function: same input, same answer, every time.
	require.Equal(t, Score("index/s042", "peerA"), Score("index/s042", "peerA"))
	require.NotEqual(t, Score("index/s042", "peerA"), Score("index/s043", "peerA"))
	require.NotEqual(t, Score("index/s042", "peerA"), Score("index/s042", "peerB"))
}

func TestDesiredIsIndependentOfInputOrder(t *testing.T) {
	peers := fleet(12)
	want := Desired("blocks/bafyfoo", peers, 3)
	require.Len(t, want, 3)

	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 50; i++ {
		shuffled := make([]Peer, len(peers))
		copy(shuffled, peers)
		rng.Shuffle(len(shuffled), func(a, b int) { shuffled[a], shuffled[b] = shuffled[b], shuffled[a] })
		require.Equal(t, want, Desired("blocks/bafyfoo", shuffled, 3))
	}
}

func TestRankDoesNotReorderTheCallersSlice(t *testing.T) {
	peers := fleet(8)
	before := make([]Peer, len(peers))
	copy(before, peers)

	Rank("index/s001", peers)
	Rank("index/s002", peers)

	require.Equal(t, before, peers, "Rank must copy: a caller's second call must not depend on its first")
}

func TestTiesAreBrokenByIdSoTheOrderIsTotal(t *testing.T) {
	// Two peers with the same id score identically; the tie-break is <= on
	// the id, so the sort is total and stable regardless of input order.
	ms := []Peer{{ID: "b", Accepts: true}, {ID: "a", Accepts: true}}

	// Construct a real tie by scoring the same id twice.
	dup := []Peer{{ID: "peer", Accepts: true}, {ID: "peer", Accepts: true}}
	r := Rank("res", dup)
	require.Equal(t, []Peer{{ID: "peer", Accepts: true}, {ID: "peer", Accepts: true}}, r)

	// And the ordinary ordering is the same both ways round.
	require.Equal(t, Rank("res", ms), Rank("res", []Peer{ms[1], ms[0]}))
}

func TestADuplicatePeerIsNeverTwoReplicas(t *testing.T) {
	// A view of the peers that lists one twice must not produce a "K=2"
	// ack set that is one node.
	got := Desired("blocks/bafyfoo", []Peer{
		{ID: "peerA", Accepts: true},
		{ID: "peerA", Accepts: true},
		{ID: "peerB", Accepts: true},
	}, 2)
	require.Equal(t, 2, len(got))
	require.NotEqual(t, got[0], got[1])
}

func TestADeclineRemovesAPeerAndPromotesTheNext(t *testing.T) {
	peers := fleet(10)
	full := Desired("blocks/bafyfoo", peers, 3)
	ranked := Rank("blocks/bafyfoo", peers)

	// Decline the top-ranked holder.
	declined := make([]Peer, len(peers))
	copy(declined, peers)
	for i := range declined {
		if declined[i].ID == full[0] {
			declined[i].Accepts = false
		}
	}
	got := Desired("blocks/bafyfoo", declined, 3)

	require.NotContains(t, got, full[0], "a declining peer is not desired")
	require.Equal(t, []string{full[1], full[2], ranked[3].ID}, got,
		"the slot goes to the next peer down the same ranking, and nothing else moves")
}

func TestAPeerCannotDeclineItselfIn(t *testing.T) {
	// Accepts is the ONLY thing a peer says, and it only ever subtracts.
	// Flipping every peer's Accepts on cannot change the answer, because
	// they were already on; flipping one off can only remove that one.
	peers := fleet(9)
	base := Desired("index/s007", peers, 3)

	for i := range peers {
		one := make([]Peer, len(peers))
		copy(one, peers)
		one[i].Accepts = false
		got := Desired("index/s007", one, 3)
		require.NotContains(t, got, peers[i].ID)
		for _, id := range base {
			if id == peers[i].ID {
				continue
			}
			require.Contains(t, got, id, "declining %s must not evict %s", peers[i].ID, id)
		}
	}
}

func TestEveryoneDecliningYieldsNoOwners(t *testing.T) {
	peers := fleet(5)
	for i := range peers {
		peers[i].Accepts = false
	}
	require.Empty(t, Desired("index/s001", peers, 3))
	require.False(t, Holds("index/s001", peers, 3, peers[0].ID))
}

func TestTargetBeyondTheFleetReturnsTheFleet(t *testing.T) {
	peers := fleet(2)
	got := Desired("index/s001", peers, 5)
	require.Len(t, got, 2, "Desired does not invent a peer to fill a slot")

	require.Nil(t, Desired("index/s001", peers, 0))
	require.Nil(t, Desired("index/s001", peers, -1))
	require.Empty(t, Desired("index/s001", nil, 3))
}

func TestOnePeerLeavingMovesOnlyWhatItHeld(t *testing.T) {
	const target = 3
	peers := fleet(12)
	leaving := peers[5].ID
	after := append(append([]Peer{}, peers[:5]...), peers[6:]...)

	moved, held := 0, 0
	for _, res := range resources(3000) {
		before := Desired(res, peers, target)
		got := Desired(res, after, target)

		if !contains(before, leaving) {
			require.Equal(t, before, got, "%s did not hold %s; its owners must not move", leaving, res)
			continue
		}
		held++
		moved++

		// Exactly one slot changed: everything that was not the departed
		// peer is still there, in the same relative order.
		var kept []string
		for _, id := range before {
			if id != leaving {
				kept = append(kept, id)
			}
		}
		require.Equal(t, kept, got[:len(kept)], "the surviving holders must not budge")
		require.Len(t, got, target)
	}

	require.Equal(t, held, moved)
	// With 12 peers and target 3, a quarter of resources listed the departed
	// peer. The bound that matters is that the other three quarters moved
	// nothing at all.
	require.Less(t, moved, 3000, "a departure must not re-home the whole keyspace")
	require.Greater(t, moved, 0)
}

func TestOnePeerJoiningTakesAtMostOneSlotPerResource(t *testing.T) {
	const target = 3
	peers := fleet(12)
	joined := append(append([]Peer{}, peers...), Peer{ID: "12D3KooW9999", Accepts: true})

	for _, res := range resources(2000) {
		before := Desired(res, peers, target)
		got := Desired(res, joined, target)
		if reflect.DeepEqual(before, got) {
			continue
		}
		require.Contains(t, got, "12D3KooW9999", "the only reason a set changes on a join is the joiner")
		diff := 0
		for _, id := range before {
			if !contains(got, id) {
				diff++
			}
		}
		require.Equal(t, 1, diff, "a join evicts exactly one holder")
	}
}

func TestPlacementSpreadsOverTheFleet(t *testing.T) {
	// Not a uniformity proof — a smoke test that the hash is not degenerate,
	// because a Score that ignored the peer would silently pass every other
	// test in this file except the reshuffle ones.
	const target = 3
	peers := fleet(10)
	count := map[string]int{}
	for _, res := range resources(3000) {
		for _, id := range Desired(res, peers, target) {
			count[id]++
		}
	}
	require.Len(t, count, 10, "every peer must own something")
	for id, n := range count {
		require.Greater(t, n, 3000*target/10/3, "%s is starved: %d", id, n)
		require.Less(t, n, 3000*target/10*3, "%s is a hotspot: %d", id, n)
	}
}

func TestTwoResourceNamespacesArePlacedIndependently(t *testing.T) {
	// The reason a bucket can be larger than one node: the index placement and
	// the byte placement are two HRW computations over the same peers, and
	// they must not correlate.
	const target = 3
	peers := fleet(9)
	same := 0
	for i := 0; i < 2000; i++ {
		idx := Desired(fmt.Sprintf("index/s%03d", i%256), peers, target)
		blk := Desired(fmt.Sprintf("blocks/bafy%d", i), peers, target)
		if reflect.DeepEqual(idx, blk) {
			same++
		}
	}
	require.Less(t, same, 200, "the two placements track each other: %d/2000 identical", same)
}

func TestHoldsAgreesWithDesired(t *testing.T) {
	peers := fleet(8)
	for _, res := range resources(200) {
		want := Desired(res, peers, 3)
		for _, m := range peers {
			require.Equal(t, contains(want, m.ID), Holds(res, peers, 3, m.ID))
		}
		require.False(t, Holds(res, peers, 3, "someone-else"))
	}
}

func TestPeerCarriesNothingAPeerCouldLieItselfInWith(t *testing.T) {
	tp := reflect.TypeOf(Peer{})
	var fields []string
	for i := 0; i < tp.NumField(); i++ {
		fields = append(fields, tp.Field(i).Name)
	}
	sort.Strings(fields)
	require.Equal(t, []string{"Accepts", "ID"}, fields,
		"a peer says who it is and that it declines, and nothing else: a self-reported "+
			"capacity scored by HRW lets a node attract other tenants' data by lying")
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// rankThenFilter is Desired as it was first written: the whole fleet ranked, then the
// accepting peers taken in order, once each.
func rankThenFilter(resource string, peers []Peer, target int) []string {
	if target <= 0 {
		return nil
	}
	out := []string{}
	for _, m := range Rank(resource, peers) {
		if !m.Accepts || slices.Contains(out, m.ID) {
			continue
		}
		out = append(out, m.ID)
		if len(out) == target {
			break
		}
	}
	return out
}

func TestDesiredIsWhatRankingTheWholeFleetGives(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for round := range 2000 {
		peers := make([]Peer, rng.Intn(40))
		for i := range peers {
			peers[i] = Peer{ID: fmt.Sprintf("peer%02d", rng.Intn(30)), Accepts: rng.Intn(4) != 0}
		}
		resource := fmt.Sprintf("index/s%03d", round)
		for _, target := range []int{0, 1, 3, 5, 12} {
			want := rankThenFilter(resource, peers, target)
			got := Desired(resource, peers, target)
			if len(want) == 0 {
				require.Empty(t, got, "round %d target %d", round, target)
				continue
			}
			require.Equal(t, want, got, "round %d target %d", round, target)
			for _, m := range peers {
				require.Equal(t, slices.Contains(want, m.ID), Holds(resource, peers, target, m.ID))
			}
		}
	}
}

func TestHoldingIsAskedWithoutAllocating(t *testing.T) {
	peers := make([]Peer, 50)
	for i := range peers {
		peers[i] = Peer{ID: fmt.Sprintf("12D3KooWpeer%03d", i), Accepts: true}
	}
	require.Zero(t, testing.AllocsPerRun(100, func() { Holds("index/s042", peers, 3, peers[10].ID) }))
	require.LessOrEqual(t, testing.AllocsPerRun(100, func() { Desired("index/s042", peers, 3) }), 1.0)
}
