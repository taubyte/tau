package rpc

import (
	"context"
	"testing"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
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
