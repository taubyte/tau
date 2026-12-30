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

// pushLost resets every identify push a node takes.
type pushLost struct{}

func (pushLost) plan(_ *rand.Rand, dir network.Direction, proto protocol.ID, p *plan) {
	if dir == network.DirInbound && proto == identify.IDPush {
		p.reset = 1
	}
}

// lists reports whether a's book lists id for b.
func lists(a, b Node, id protocol.ID) bool {
	book, err := a.Host().Peerstore().GetProtocols(b.ID())
	return err == nil && slices.Contains(book, id)
}

// A PROTOCOL A NODE BEGAN TO SERVE IS LEARNT THOUGH THE PUSH THAT TOLD IT WAS LOST.
// identify tells a connected peer of a change once, in a push, so the peer is asked
// for its identify message again.
func TestAProtocolWhosePushWasLostIsLearnt(t *testing.T) {
	m := faultyNet(t, Profile{Name: "push-lost", Faults: []Fault{pushLost{}}})
	a, b := linked(t, m)
	require.NoError(t, a.Host().Connect(t.Context(), peercore.AddrInfo{ID: b.ID(), Addrs: b.Host().Addrs()}))
	require.Eventually(t, func() bool { return knows(a, b) && knows(b, a) }, 5*time.Second, 10*time.Millisecond)

	const late = protocol.ID("/tau/test/identify/late")
	before := m.Faulted(a.ID(), b.ID())
	// A reset can overtake the answer to the negotiation the handler runs after.
	b.Host().SetStreamHandler(late, func(s network.Stream) { s.Close() })
	require.Eventually(t, func() bool { return m.Faulted(a.ID(), b.ID()) > before }, 5*time.Second, 10*time.Millisecond,
		"no push was lost")
	require.Eventually(t, func() bool { return lists(a, b, late) }, 10*time.Second, 10*time.Millisecond,
		"a protocol whose push was lost stayed unknown")
}

// A NODE IDENTIFY FAILED ON IS IDENTIFIED AGAIN THOUGH A STREAM TO IT WAS NEGOTIATED
// since: the book then holds that one protocol, and none of what identify tells.
func TestANodeIdentifyFailedOnIsIdentifiedAgainThoughAStreamReachedIt(t *testing.T) {
	m := faultyNet(t, Profile{Name: "answer-lost", Faults: []Fault{&answerLost{}}})
	a, b := linked(t, m)
	require.NoError(t, a.Host().Connect(t.Context(), peercore.AddrInfo{ID: b.ID(), Addrs: b.Host().Addrs()}))
	const negotiated = protocol.ID("/tau/test/identify/negotiated")
	require.NoError(t, a.Host().Peerstore().AddProtocols(b.ID(), negotiated))
	require.NoError(t, b.Host().Peerstore().AddProtocols(a.ID(), negotiated))
	require.Eventually(t, func() bool { return knows(a, b) && knows(b, a) }, 5*time.Second, 10*time.Millisecond,
		"a node identify failed on stayed unknown")
	require.NotZero(t, m.Faulted(a.ID(), b.ID()), "no answer was lost")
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
