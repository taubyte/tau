package client

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/rpc"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// pooled is a pool over r, closed with the test.
func pooled(t *testing.T, h host.Host, r discovery.Resolver, p protocol.ID, max int) *Pool {
	t.Helper()
	pool := newPool(h, r, p, max)
	t.Cleanup(pool.Close)
	return pool
}

func TestAPeerThatDoesNotServeTheProtocolIsUnavailable(t *testing.T) {
	mn := newMocknet(t)
	caller := newHost(t, mn)
	silent := newHost(t, mn) // linked, alive, listening on nothing

	p := pooled(t, caller, discovery.Static(silent.ID()), anyProtocol, 4)

	var seen error
	err := p.Do(t.Context(), func(c *rpc.Client) error {
		identities := authv1connect.NewIdentityServiceClient(c.HTTP(), c.URL())
		_, seen = identities.Admit(t.Context(), connect.NewRequest(&authv1.Caller{Forge: "github.com", Subject: "1"}))
		return seen
	})

	require.Error(t, seen)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(seen),
		"a peer not serving the protocol must be Unavailable, or Pool.Do needs a second branch")
	require.ErrorIs(t, err, ErrNoBackend)
}

func TestDoWalksPastUnavailableAndStopsOnAnAnswer(t *testing.T) {
	mn := newMocknet(t)
	caller := newHost(t, mn)
	unavailable := newHost(t, mn)
	answering := newHost(t, mn)

	p := pooled(t, caller, discovery.Static(unavailable.ID(), answering.ID()), anyProtocol, 4)

	var tried []peer.ID
	err := p.Do(t.Context(), func(c *rpc.Client) error {
		// The URL's authority is the peer id, which is how a caller knows
		// which peer a client reaches without asking the transport.
		tried = append(tried, peer.ID(""))
		if len(tried) == 1 {
			return connect.NewError(connect.CodeUnavailable, errors.New("not the leader"))
		}
		return nil
	})

	require.NoError(t, err)
	require.Len(t, tried, 2, "the first peer's Unavailable must move on to the second")
}

func TestDoReturnsAnyOtherCodeImmediately(t *testing.T) {
	mn := newMocknet(t)
	caller := newHost(t, mn)

	p := pooled(t, caller, discovery.Static(newHost(t, mn).ID(), newHost(t, mn).ID()), anyProtocol, 4)

	calls := 0
	err := p.Do(t.Context(), func(c *rpc.Client) error {
		calls++
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("job is not terminal"))
	})

	require.Equal(t, 1, calls, "a FailedPrecondition is an answer, not a routing problem")
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.NotErrorIs(t, err, ErrNoBackend)
}

func TestDoWithNoPeersIsErrNoBackend(t *testing.T) {
	mn := newMocknet(t)
	p := pooled(t, newHost(t, mn), discovery.Static(), anyProtocol, 4)

	called := false
	err := p.Do(t.Context(), func(*rpc.Client) error { called = true; return nil })
	require.ErrorIs(t, err, ErrNoBackend)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "nobody to ask is come back, as everybody deferring is")
	require.False(t, called)
}

// failingResolver is a Resolver whose Peers never answers, which is what a live
// discovery.Discovery does when the context ends before a peer is found.
type failingResolver struct{ failed []peer.ID }

func (f *failingResolver) Any(ctx context.Context) (peer.ID, error) { return "", ctx.Err() }
func (f *failingResolver) Peers(context.Context, int) ([]peer.ID, error) {
	return nil, errors.New("nothing found")
}
func (f *failingResolver) Known() []peer.ID  { return nil }
func (f *failingResolver) Failed(id peer.ID) { f.failed = append(f.failed, id) }

func TestDoReportsAResolverFailureAsNoBackend(t *testing.T) {
	mn := newMocknet(t)
	p := pooled(t, newHost(t, mn), &failingResolver{}, anyProtocol, 4)

	err := p.Do(t.Context(), func(*rpc.Client) error { return nil })
	require.ErrorIs(t, err, ErrNoBackend)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestAnUnavailablePeerIsReportedAndDropped(t *testing.T) {
	mn := newMocknet(t)
	caller := newHost(t, mn)
	dead := newHost(t, mn)

	r := &recordingResolver{peers: []peer.ID{dead.ID()}}
	p := pooled(t, caller, r, anyProtocol, 4)

	err := p.Do(t.Context(), func(*rpc.Client) error {
		return connect.NewError(connect.CodeUnavailable, errors.New("down"))
	})
	require.ErrorIs(t, err, ErrNoBackend)
	require.Equal(t, []peer.ID{dead.ID()}, r.failed)
	require.Equal(t, 0, p.held())
}

// waitingResolver waits, as a live discovery.Discovery does, until it knows as
// many peers as it is asked for.
type waitingResolver struct{ known []peer.ID }

func (w *waitingResolver) Any(ctx context.Context) (peer.ID, error) { return "", ctx.Err() }
func (w *waitingResolver) Peers(ctx context.Context, want int) ([]peer.ID, error) {
	if len(w.known) >= want {
		return w.known[:want], nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (w *waitingResolver) Known() []peer.ID { return w.known }
func (w *waitingResolver) Failed(peer.ID)   {}

// A cloud with one auth node is asked at once by a pool that would hold four.
func TestAPoolLargerThanTheCloudDoesNotWaitToFillIt(t *testing.T) {
	mn := newMocknet(t)
	only := newHost(t, mn)
	p := pooled(t, newHost(t, mn), &waitingResolver{known: []peer.ID{only.ID()}}, anyProtocol, 4)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var asked []peer.ID
	require.NoError(t, p.Do(ctx, func(c *rpc.Client) error {
		asked = append(asked, only.ID())
		return nil
	}))
	require.Equal(t, []peer.ID{only.ID()}, asked)
}

type recordingResolver struct {
	peers  []peer.ID
	failed []peer.ID
}

func (r *recordingResolver) Any(context.Context) (peer.ID, error)          { return r.peers[0], nil }
func (r *recordingResolver) Peers(context.Context, int) ([]peer.ID, error) { return r.peers, nil }
func (r *recordingResolver) Known() []peer.ID                              { return r.peers }
func (r *recordingResolver) Failed(id peer.ID)                             { r.failed = append(r.failed, id) }

// held is the number of cached clients. It exists for the eviction test: the
// bound is the whole reason the cache is safe to keep.
func (p *Pool) held() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.clients)
}

func TestThePoolNeverHoldsMoreThanItsBound(t *testing.T) {
	mn := newMocknet(t)
	caller := newHost(t, mn)

	var ids []peer.ID
	for range 5 {
		ids = append(ids, newHost(t, mn).ID())
	}

	p := pooled(t, caller, discovery.Static(ids...), anyProtocol, 2)

	// Every peer answers Unavailable, so Do walks all the ones it asked for.
	// It asks for max, so at most max clients are ever built — and the drop on
	// Unavailable means none are left behind either.
	require.ErrorIs(t, p.Do(t.Context(), func(*rpc.Client) error {
		return connect.NewError(connect.CodeUnavailable, errors.New("down"))
	}), ErrNoBackend)
	require.LessOrEqual(t, p.held(), 2)

	// Now with peers that answer, so nothing is dropped and the cache fills.
	calls := 0
	require.NoError(t, p.Do(t.Context(), func(*rpc.Client) error {
		calls++
		return nil
	}))
	require.Equal(t, 1, calls)
	require.LessOrEqual(t, p.held(), 2)
}

func TestAClientIsReusedBetweenCalls(t *testing.T) {
	mn := newMocknet(t)
	caller := newHost(t, mn)
	server := serveAuth(t, mn)

	p := pooled(t, caller, discovery.Static(server.ID()), anyProtocol, 4)

	var first, second *rpc.Client
	require.NoError(t, p.Do(t.Context(), func(c *rpc.Client) error { first = c; return nil }))
	require.NoError(t, p.Do(t.Context(), func(c *rpc.Client) error { second = c; return nil }))
	require.Same(t, first, second)
}

func TestCloseIsIdempotentAndStopsDo(t *testing.T) {
	mn := newMocknet(t)
	p := newPool(newHost(t, mn), discovery.Static(newHost(t, mn).ID()), anyProtocol, 4)

	require.NoError(t, p.Do(t.Context(), func(*rpc.Client) error { return nil }))
	p.Close()
	p.Close()

	require.ErrorIs(t, p.Do(t.Context(), func(*rpc.Client) error { return nil }), ErrClosed)
	require.Equal(t, 0, p.held())
}

func TestADialThatCannotBeBuiltIsTriedPastRatherThanReturned(t *testing.T) {
	mn := newMocknet(t)
	caller := newHost(t, mn)
	good := serveAuth(t, mn)

	// An empty peer id fails rpc.NewClient's Validate; the next peer answers.
	p := pooled(t, caller, discovery.Static(peer.ID(""), good.ID()), anyProtocol, 4)

	calls := 0
	require.NoError(t, p.Do(t.Context(), func(*rpc.Client) error { calls++; return nil }))
	require.Equal(t, 1, calls)
}

func TestCloseDuringADoIsRefusedRatherThanRaced(t *testing.T) {
	mn := newMocknet(t)
	caller := newHost(t, mn)
	target := newHost(t, mn).ID()

	t.Run("between resolving and dialling", func(t *testing.T) {
		var p *Pool
		r := &hookResolver{peers: []peer.ID{target}, onPeers: func() { p.Close() }}
		p = newPool(caller, r, anyProtocol, 4)

		require.ErrorIs(t, p.Do(t.Context(), func(*rpc.Client) error { return nil }), ErrClosed)
	})

	t.Run("between the call and the drop", func(t *testing.T) {
		p := newPool(caller, discovery.Static(target), anyProtocol, 4)

		err := p.Do(t.Context(), func(*rpc.Client) error {
			p.Close()
			return connect.NewError(connect.CodeUnavailable, errors.New("down"))
		})
		require.ErrorIs(t, err, ErrNoBackend)
		require.Equal(t, 0, p.held())
	})
}

// hookResolver runs onPeers whenever the pool resolves, whether it read what is
// known or waited for a peer.
type hookResolver struct {
	peers   []peer.ID
	onPeers func()
}

func (h *hookResolver) Any(context.Context) (peer.ID, error) { return h.peers[0], nil }
func (h *hookResolver) Peers(context.Context, int) ([]peer.ID, error) {
	return h.Known(), nil
}
func (h *hookResolver) Known() []peer.ID {
	if h.onPeers != nil {
		h.onPeers()
	}
	return h.peers
}
func (h *hookResolver) Failed(peer.ID) {}

func TestNoPeersAndNoErrorIsStillNoBackend(t *testing.T) {
	mn := newMocknet(t)
	p := pooled(t, newHost(t, mn), &hookResolver{}, anyProtocol, 4)

	err := p.Do(t.Context(), func(*rpc.Client) error { return nil })
	require.ErrorIs(t, err, ErrNoBackend)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestTheOldestClientIsEvictedOnceTheBoundIsReached(t *testing.T) {
	mn := newMocknet(t)
	caller := newHost(t, mn)

	var ids []peer.ID
	for range 4 {
		ids = append(ids, newHost(t, mn).ID())
	}

	r := &hookResolver{peers: ids}
	p := pooled(t, caller, r, anyProtocol, 2)

	for i := range ids {
		r.peers = append(ids[i:], ids[:i]...) // a different peer leads each time
		require.NoError(t, p.Do(t.Context(), func(*rpc.Client) error { return nil }))
		require.LessOrEqual(t, p.held(), 2, "the cache must never grow past its bound")
	}
	require.Equal(t, 2, p.held())
}
