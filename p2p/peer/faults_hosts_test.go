package peer

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	peercore "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"
)

// holding is a partition that keeps the cuts it is asked for, and fails them with
// err.
type holding struct {
	err  error
	cuts [][2]peercore.ID
}

func (h *holding) Cut(a, b peercore.ID, _ time.Duration) error {
	h.cuts = append(h.cuts, [2]peercore.ID{a, b})
	return h.err
}

func (h *holding) IsCut(peercore.ID, peercore.ID) bool { return len(h.cuts) > 0 }

// A NETWORK OF ITS OWN HAS ITS STREAMS PLANNED AS A MOCKNET'S ARE, and takes its
// nodes apart its own way.
func TestFaultsPlanTheStreamsOfANetworkOfItsOwn(t *testing.T) {
	m := NewMocknet()
	t.Cleanup(func() { m.Close() })
	a, b := pair(t, m)
	cutting := NewFaults(Profile{Name: "cutting", Faults: []Fault{Cut{Rate: 1, For: Span{Min: time.Hour}}}}, 1)
	cutting.Made(a.ID())
	cutting.Made(b.ID())

	apart := &holding{}
	_, err := cutting.Open(t.Context(), a.Host(), b.ID(), []protocol.ID{echoed}, apart)
	require.ErrorIs(t, err, ErrCut)
	require.Equal(t, [][2]peercore.ID{{a.ID(), b.ID()}}, apart.cuts)

	failing := errors.New("the network could not take them apart")
	_, err = cutting.Open(t.Context(), a.Host(), b.ID(), []protocol.ID{echoed}, &holding{err: failing})
	require.ErrorIs(t, err, failing)

	s, err := NewFaults(quiet, 1).Open(t.Context(), a.Host(), b.ID(), []protocol.ID{echoed}, &holding{})
	require.NoError(t, err)
	_, err = s.Write([]byte("hi"))
	require.NoError(t, err)
	require.NoError(t, s.CloseWrite())
	answer, err := io.ReadAll(s)
	require.NoError(t, err)
	require.Equal(t, "hi", string(answer))

	resetting := NewFaults(Profile{Name: "resetting", Faults: []Fault{Reset{Rate: 1, Within: 1}}}, 1)
	read := make(chan error, 1)
	b.Host().SetStreamHandler(echoed, func(s network.Stream) {
		_, err := resetting.Accepted(s).Read(make([]byte, 1))
		read <- err
	})
	s, err = a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	_, err = s.Write([]byte("asked"))
	require.NoError(t, err)
	require.ErrorIs(t, <-read, network.ErrReset)
}
