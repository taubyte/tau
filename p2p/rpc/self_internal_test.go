package rpc

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

func selfOf(t *testing.T) *selfHost {
	t.Helper()
	h, err := libp2p.New(libp2p.NoListenAddrs)
	require.NoError(t, err)
	t.Cleanup(func() { h.Close() })
	return Self(h).(*selfHost)
}

// The far end of a conn a node opened to itself is the node.
func TestTheSelfRouteIsAddressedAsTheNode(t *testing.T) {
	s := selfOf(t)
	l, err := s.listen("/tau/test/self/v1")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	require.Equal(t, "self", l.Addr().Network())
	require.Equal(t, s.ID().String(), l.Addr().String())
}

// Either end of a conn to itself names the node as the far end, and keeps the
// deadlines and the close a pipe has.
func TestAConnToItselfKeepsAPipesDeadlinesAndClose(t *testing.T) {
	id := peer.ID("node")
	a, b := selfPipe(id)
	t.Cleanup(func() { a.Close(); b.Close() })
	require.Equal(t, id, a.RemotePeerID())
	require.Equal(t, id, b.RemotePeerID())
	require.Equal(t, "pipe", a.LocalAddr().Network())
	require.Equal(t, "pipe", a.RemoteAddr().Network())

	past := time.Now().Add(-time.Second)
	one := make([]byte, 1)
	require.NoError(t, a.SetReadDeadline(past))
	_, err := a.Read(one)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	require.NoError(t, a.SetWriteDeadline(past))
	_, err = a.Write(one)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

	require.NoError(t, b.SetDeadline(past))
	_, err = b.Read(one)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	_, err = b.Write(one)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)

	require.NoError(t, a.Close())
	require.ErrorIs(t, b.SetDeadline(time.Time{}), io.ErrClosedPipe)
	_, err = b.Read(one)
	require.ErrorIs(t, err, io.EOF)
	_, err = b.Write(one)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.ErrorIs(t, a.SetDeadline(past), io.ErrClosedPipe)
}

// A call nobody accepts waits for its caller, and ends with it.
func TestACallToItselfEndsWithItsCaller(t *testing.T) {
	s := selfOf(t)
	l, err := s.listen("/tau/test/self/v1")
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.dial(ctx, "/tau/test/self/v1")
	require.ErrorIs(t, err, context.Canceled)
}

// A server closing while a call waits to be accepted turns the call away as never
// having reached it.
func TestACallToItselfWaitingWhileTheServerClosesIsUnreached(t *testing.T) {
	s := selfOf(t)
	l, err := s.listen("/tau/test/self/v1")
	require.NoError(t, err)

	dialled := make(chan error, 1)
	go func() {
		_, err := s.dial(t.Context(), "/tau/test/self/v1")
		dialled <- err
	}()
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, l.Close())
	select {
	case err := <-dialled:
		require.ErrorIs(t, err, ErrNotServedHere)
		require.True(t, Unreached(err))
	case <-time.After(5 * time.Second):
		t.Fatal("the call outlived the server")
	}
}
