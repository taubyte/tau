package raft

import (
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	raftv1 "github.com/taubyte/tau/pkg/proto/gen/tau/raft/v1"
)

// listening keeps the frames a wire hands it and counts the peers it could not reach.
type listening struct {
	got  chan *raftv1.Frame
	lost atomic.Int32
}

func (l *listening) received(_ peer.ID, frame *raftv1.Frame) {
	select {
	case l.got <- frame:
	default:
	}
}

func (l *listening) unreachable(peer.ID, *raftv1.Frame) { l.lost.Add(1) }
func (*listening) sent(peer.ID, *raftv1.Frame)          {}

// draining ends its side of a stream and reads on, as a mock host does with a stream
// it refused after a lazy negotiation.
type draining struct{}

func (draining) stream(s network.Stream) {
	s.CloseWrite()
	io.Copy(io.Discard, s)
	s.Close()
}

// A LINK HEARS ITS STREAM END WITHOUT A RESET: a peer that closed its side and reads
// on takes every frame and hands none to an engine. The link says the peer is
// unreachable, and reaches the engine that runs there next.
func TestALinkWhosePeerEndedItsSideDialsAgain(t *testing.T) {
	nodes := linked(t, peertest.Net(t), 2)
	a, b := nodes[0], nodes[1]
	b.Host().SetStreamHandler(EngineProtocol, draining{}.stream)

	from := &listening{got: make(chan *raftv1.Frame, 1)}
	wa := newEngineWire(t.Context(), a.Host(), from)
	t.Cleanup(wa.close)
	frame := benchFrame(t, 1, 0)
	require.Eventually(t, func() bool {
		wa.send(b.ID(), frame)
		return from.lost.Load() > 0
	}, 5*time.Second, 10*time.Millisecond, "frames into a stream nobody reads were never missed")

	to := &listening{got: make(chan *raftv1.Frame, 1)}
	wb := newEngineWire(t.Context(), b.Host(), to)
	t.Cleanup(wb.close)
	require.Eventually(t, func() bool {
		wa.send(b.ID(), frame)
		return len(to.got) > 0
	}, 5*time.Second, 10*time.Millisecond, "the link never reached the engine that came up")
}
