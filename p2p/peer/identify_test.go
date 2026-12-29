package peer

import (
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	peercore "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/protocol/identify"
	"github.com/stretchr/testify/require"
)

// answerLost resets the answer on the first stream any node of its network takes.
// The first stream a pair that has just connected opens is identify's.
type answerLost struct{ taken atomic.Bool }

func (f *answerLost) plan(_ *rand.Rand, dir network.Direction, _ protocol.ID, p *plan) {
	if dir == network.DirInbound && f.taken.CompareAndSwap(false, true) {
		p.reset = 1
	}
}

// knows reports whether a's book lists b, which identify alone writes there.
func knows(a, b Node) bool {
	book, err := a.Host().Peerstore().GetProtocols(b.ID())
	return err == nil && slices.Contains(book, identify.ID)
}

// A NODE IDENTIFY FAILED ON IS IDENTIFIED AGAIN. Identify runs once on a
// connection, so the node is connected to again for identify to run on a new one.
func TestANodeIdentifyFailedOnIsIdentifiedAgain(t *testing.T) {
	m := faultyNet(t, Profile{Name: "answer-lost", Faults: []Fault{&answerLost{}}})
	a, b := linked(t, m)
	require.NoError(t, a.Host().Connect(t.Context(), peercore.AddrInfo{ID: b.ID(), Addrs: b.Host().Addrs()}))
	require.Eventually(t, func() bool { return knows(a, b) && knows(b, a) }, 5*time.Second, 10*time.Millisecond,
		"a node identify failed on stayed unknown")
	require.NotZero(t, m.Faulted(a.ID(), b.ID()), "no answer was lost")
}
