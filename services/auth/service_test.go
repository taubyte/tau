package auth

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// started is auth started on a node of its own, which runs running beside it.
func started(t *testing.T, running ...any) (*Service, *node) {
	t.Helper()
	n := newNode(t, peertest.Net(t), append([]any{shared{}}, running...)...)
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	return s, n
}

// reach dials auth on n from another node of n's.
func reach(t *testing.T, mn interface {
	LinkAll() error
}, from, n *node) *rpc.Client {
	t.Helper()
	require.NoError(t, mn.LinkAll())
	require.NoError(t, from.Host().Connect(t.Context(), libp2ppeer.AddrInfo{ID: n.ID(), Addrs: n.Host().Addrs()}))
	c, err := rpc.NewClient(from.Host(), n.ID(), Protocol)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

func TestAuthAnswersOverItsNodesProtocol(t *testing.T) {
	mn := peertest.Net(t)
	n := newNode(t, mn, shared{})
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))

	client := reach(t, mn, newNode(t, mn), n)
	_, err = authv1connect.NewIdentityServiceClient(client.HTTP(), client.URL()).
		Admit(t.Context(), connect.NewRequest(&authv1.Caller{Forge: "github.com"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "the answer came from the handler, not from a transport failure")
}

func TestAuthServesOnceAndClosesOnce(t *testing.T) {
	s, n := started(t)
	assert.Error(t, s.serve(t.Context()), "a second listener")
	assert.Error(t, refusal(t, n), "a second auth on one node took its protocol")

	require.NoError(t, s.Close())
	assert.NoError(t, s.Close())
	assert.Error(t, s.serve(t.Context()), "a listener after Close, which nobody would ever stop")
}

func TestAClosedAuthThatNeverStartedStaysClosed(t *testing.T) {
	s, err := New(newNode(t, peertest.Net(t), shared{}))
	require.NoError(t, err)
	assert.NoError(t, s.Close())
	assert.NoError(t, s.Close())
	assert.Error(t, s.serve(t.Context()))
}

func TestASpentListenerIsNotQuietlyReplaced(t *testing.T) {
	n := newNode(t, peertest.Net(t), shared{})
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	require.NoError(t, s.Start(ctx))
	cancel()
	<-s.server.Done()

	assert.Error(t, s.serve(t.Context()), "a spent Service must not quietly start a second listener")
}

func TestDescriptor(t *testing.T) {
	assert.Equal(t, "auth", Descriptor.Name)
	assert.True(t, Descriptor.Public)
	assert.Equal(t, Protocol, Descriptor.Protocol)
}
