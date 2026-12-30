package client_test

import (
	"errors"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
)

// asker is a client on a node of its own, reaching the placement served on mock.
func asker(t *testing.T) (*placements.Client, *placementtest.Placement) {
	t.Helper()
	c, mock, _ := askerOn(t)
	return c, mock
}

func askerOn(t *testing.T) (*placements.Client, *placementtest.Placement, *servicetest.Instance) {
	t.Helper()
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	mock := placementtest.Serve(t, at)
	in := servicetest.New(t, mn, at)
	finds(t, in, placements.Protocol)
	c := placements.New(in.Node)
	t.Cleanup(func() { c.Close() })
	return c, mock, in
}

// aDay has every client on in pause a day before it asks again, so a call that
// answers at all paused nowhere.
func aDay(in *servicetest.Instance) {
	rpc.SetRetry(in.Node, rpc.Retry{First: 24 * time.Hour, Max: 24 * time.Hour, For: 24 * time.Hour})
}

func finds(t *testing.T, in *servicetest.Instance, id protocol.ID) {
	t.Helper()
	require.Eventually(t, func() bool { return len(discovery.Find(in, id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
}

func peers(t *testing.T, n int) []libp2ppeer.ID {
	t.Helper()
	mn := peertest.Net(t)
	out := make([]libp2ppeer.ID, n)
	for i := range out {
		node := mn.Mock(t.Context())
		t.Cleanup(node.Close)
		out[i] = node.ID()
	}
	return out
}

// THE WORKERS HOLDING AN INSTANCE COME FIRST, then the deployment's in placement's
// order, each named once; a worker the handle's advice names without an instance is
// not hot, and keeps its place in the deployment's order.
func TestTheWorkersPlacedAreTheHotOnesThenTheDeployments(t *testing.T) {
	c, mock := asker(t)
	p := peers(t, 4)
	mock.Set(service.Worker, "shop/prod/fn", placements.Advice{Candidates: []placements.Candidate{
		{Peer: p[2], Holds: true}, {Peer: p[3]},
	}})
	mock.Set(service.Worker, placements.Deployment("shop", "prod"), placements.Advice{Candidates: []placements.Candidate{
		{Peer: p[0], Holds: true}, {Peer: p[2]}, {Peer: p[3]}, {Peer: p[1]},
	}})

	got, err := c.Workers(t.Context(), "shop/prod/fn", "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, []libp2ppeer.ID{p[2], p[0], p[3], p[1]}, got)

	got, err = c.Workers(t.Context(), "", "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, []libp2ppeer.ID{p[0], p[2], p[3], p[1]}, got, "with no handle, the deployment's order")
}

// A worker holding an instance is named even where the deployment's advice names
// nobody.
func TestAHotWorkerIsNamedWithoutTheDeploymentsAdvice(t *testing.T) {
	c, mock := asker(t)
	p := peers(t, 1)
	mock.Set(service.Worker, "shop/prod/fn", placements.Advice{Candidates: []placements.Candidate{{Peer: p[0], Holds: true}}})

	got, err := c.Workers(t.Context(), "shop/prod/fn", "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, []libp2ppeer.ID{p[0]}, got)
}

// NOTHING PLACED IS SAID AT ONCE. The node's retry is set so that one pause would
// last a day: an answer at all means nothing paused.
func TestNothingPlacedIsSaidAtOnce(t *testing.T) {
	c, _, in := askerOn(t)
	aDay(in)
	_, err := c.Workers(t.Context(), "shop/prod/fn", "shop", "prod")
	require.ErrorIs(t, err, placements.ErrNonePlaced)
	_, err = c.Workers(t.Context(), "", "shop", "prod")
	require.ErrorIs(t, err, placements.ErrNonePlaced)
}

// A PLACEMENT THAT CANNOT BE ASKED IS SAID AT ONCE: none found is ErrUnreachable, and
// one that fails its answer is that failure.
func TestAPlacementThatCannotBeAskedIsSaidAtOnce(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	aDay(in)
	c := placements.New(in.Node)
	t.Cleanup(func() { c.Close() })
	_, err := c.Workers(t.Context(), "shop/prod/fn", "shop", "prod")
	require.ErrorIs(t, err, placements.ErrUnreachable)
	_, err = c.Workers(t.Context(), "", "shop", "prod")
	require.ErrorIs(t, err, placements.ErrUnreachable)

	failing, mock := asker(t)
	mock.Fail(errors.New("placement is out"))
	_, err = failing.Workers(t.Context(), "shop/prod/fn", "shop", "prod")
	require.ErrorContains(t, err, "placement is out")
	_, err = failing.Workers(t.Context(), "", "shop", "prod")
	require.ErrorContains(t, err, "placement is out")
}
