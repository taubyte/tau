package peer

import (
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	peercore "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"
)

// refusing is a host whose first streams fail to open, as a refused dial does.
type refusing struct {
	host.Host
	refuse atomic.Int32
	tried  atomic.Int32
}

func (h *refusing) NewStream(ctx context.Context, p peercore.ID, pids ...protocol.ID) (network.Stream, error) {
	h.tried.Add(1)
	if h.refuse.Add(-1) >= 0 {
		return nil, ErrRefused
	}
	return h.Host.NewStream(ctx, p, pids...)
}

func refusingFrom(a Node, refuse int32) *refusing {
	h := &refusing{Host: a.(*node).host}
	h.refuse.Store(refuse)
	return h
}

// A GOSSIP STREAM THAT FAILS TO OPEN to a connected peer speaking the protocol is
// opened again until it opens.
func TestAGossipStreamThatFailedToOpenIsOpenedAgain(t *testing.T) {
	a, b := pair(t, NewMocknet())
	a.Host().Peerstore().AddProtocols(b.ID(), echoed)
	h := refusingFrom(a, 3)

	s, err := gossipHost{h}.NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	defer s.Close()
	require.Equal(t, int32(4), h.tried.Load())

	_, err = s.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, s.CloseWrite())
	got, err := io.ReadAll(s)
	require.NoError(t, err)
	require.Equal(t, "ping", string(got))
}

// A stream to a peer that does not speak the protocol, or is not connected, is not
// opened again: nothing says it ever will open.
func TestAGossipStreamNoPeerWillTakeIsNotOpenedAgain(t *testing.T) {
	m := NewMocknet()
	a, b := pair(t, m)
	h := refusingFrom(a, 1)
	_, err := gossipHost{h}.NewStream(t.Context(), b.ID(), echoed)
	require.ErrorIs(t, err, ErrRefused)
	require.Equal(t, int32(1), h.tried.Load(), "a peer identify never said speaks it")

	apart := m.Mock(t.Context())
	t.Cleanup(apart.Close)
	a.Host().Peerstore().AddProtocols(apart.ID(), echoed)
	h = refusingFrom(a, 1)
	_, err = gossipHost{h}.NewStream(t.Context(), apart.ID(), echoed)
	require.ErrorIs(t, err, ErrRefused)
	require.Equal(t, int32(1), h.tried.Load(), "a peer not connected")
}
