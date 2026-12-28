package raft

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
)

// A MEMBER'S LEADERSHIP IS IT IN A TERM: it names the member and the term it leads
// in, moves when the lead does, comes back in a later term, and a closed member leads
// in none.
func TestCluster_LeadershipIsAMemberInATerm(t *testing.T) {
	mn := peertest.Net(t)
	const namespace = "leadership-is-a-member-in-a-term"
	// A leadership transfer has one election timeout to finish in.
	timeouts := TimeoutConfig{
		HeartbeatTimeout:   time.Second,
		ElectionTimeout:    time.Second,
		CommitTimeout:      50 * time.Millisecond,
		LeaderLeaseTimeout: 500 * time.Millisecond,
		SnapshotInterval:   time.Minute,
		SnapshotThreshold:  1000,
	}
	nodeA, nodeB := newMockNode(t, mn), newMockNode(t, mn)
	require.NoError(t, mn.LinkAll())

	a, err := New(nodeA, namespace, WithTimeouts(timeouts), WithForceBootstrap())
	require.NoError(t, err)
	defer a.Close()
	waitLeader(t, a, 10*time.Second)
	require.Eventually(t, a.IsLeader, 10*time.Second, 20*time.Millisecond)

	first, leads := a.Leadership()
	require.True(t, leads)
	require.Same(t, getClusterInternal(a).current(), first.member)
	require.Equal(t, getClusterInternal(a).current().raft.Term(), first.term)
	again, _ := a.Leadership()
	require.True(t, first == again, "a leadership is the same one until it moves")

	require.NoError(t, nodeB.Host().Connect(t.Context(), peer.AddrInfo{ID: nodeA.ID(), Addrs: nodeA.Host().Addrs()}))
	b, err := New(nodeB, namespace, WithTimeouts(timeouts), WithBootstrapTimeout(5*time.Second))
	require.NoError(t, err)
	defer b.Close()
	require.Eventually(t, func() bool {
		ofA, errA := a.Members()
		ofB, errB := b.Members()
		return errA == nil && errB == nil && len(ofA) == 2 && len(ofB) == 2
	}, 10*time.Second, 20*time.Millisecond, "b never joined a")

	handOff := func(from, to Cluster) {
		t.Helper()
		require.Eventually(t, func() bool {
			if !to.IsLeader() && from.IsLeader() {
				from.TransferLeadership()
			}
			return to.IsLeader()
		}, 20*time.Second, 50*time.Millisecond, "the lead never moved")
	}

	handOff(a, b)
	ofB, leads := b.Leadership()
	require.True(t, leads)
	require.True(t, first != ofB)
	require.Eventually(t, func() bool {
		_, leads := a.Leadership()
		return !leads
	}, 10*time.Second, 20*time.Millisecond, "a still leads once b does")

	handOff(b, a)
	back, leads := a.Leadership()
	require.True(t, leads)
	require.Same(t, first.member, back.member)
	require.Greater(t, back.term, first.term, "a member wins the lead back in a later term")
	require.True(t, first != back)

	require.NoError(t, a.Close())
	closed, leads := a.Leadership()
	require.False(t, leads)
	require.True(t, closed == Leadership{})
}

// leadingGroups is n groups of one on one node, and so on one engine, each leading.
func leadingGroups(b *testing.B, n int) []Cluster {
	b.Helper()
	mn := peertest.Net(b)
	node := mn.Mock(b.Context())
	b.Cleanup(node.Close)
	groups := make([]Cluster, n)
	for i := range groups {
		cl, err := New(node, fmt.Sprintf("leadership-%d", i), WithTimeouts(testTimeoutConfig()), WithForceBootstrap())
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { cl.Close() })
		ctx, cancel := context.WithTimeout(b.Context(), 10*time.Second)
		err = cl.WaitForLeader(ctx)
		cancel()
		if err != nil {
			b.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); !cl.IsLeader(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				b.Fatalf("group %d never led", i)
			}
		}
		groups[i] = cl
	}
	return groups
}

// BenchmarkLeadership is the read a leader-only cache makes twice a call, on one
// group and from every core at once over several groups sharing one engine, as a
// host's services' groups do; IsLeader alongside, for what one read costs already.
func BenchmarkLeadership(b *testing.B) {
	groups := leadingGroups(b, 8)
	b.Run("one", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			groups[0].Leadership()
		}
	})
	b.Run("parallel", func(b *testing.B) {
		var next atomic.Int64
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			g := groups[next.Add(1)%int64(len(groups))]
			for pb.Next() {
				g.Leadership()
			}
		})
	})
	b.Run("parallel-IsLeader", func(b *testing.B) {
		var next atomic.Int64
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			g := groups[next.Add(1)%int64(len(groups))]
			for pb.Next() {
				g.IsLeader()
			}
		})
	})
	for i, g := range groups {
		if _, leads := g.Leadership(); !leads {
			b.Fatalf("group %d stopped leading during the run", i)
		}
	}
}
