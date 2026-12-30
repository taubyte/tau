package client_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	heldv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1/heldv1connect"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
)

// told counts the times a client says an answer it caches changed.
type told struct{ n atomic.Int64 }

func (t *told) Changed() { t.n.Add(1) }

// A client finds no placement and says so, for a report, an ask and advice alike.
func TestAClientWithNoPlacementSaysItIsUnreachable(t *testing.T) {
	ctx := t.Context()
	in := servicetest.New(t, peertest.Net(t))
	c := placements.New(in.Node)
	t.Cleanup(func() { c.Close() })

	require.ErrorIs(t, c.Update(ctx, "worker", placements.Report{}), placements.ErrUnreachable)
	_, _, err := c.Provision(ctx, "worker", "r")
	require.ErrorIs(t, err, placements.ErrUnreachable)
	_, err = c.Advise(ctx, "worker", "r")
	require.Error(t, err)
	_, err = c.Carried(ctx, "worker", "r")
	require.Error(t, err)
	_, err = c.Carrying(ctx, "worker", "r", in.ID())
	require.Error(t, err)
}

// Advice is a hint every caller has an answer of its own to: a client finding no
// placement says so at once, however long its node's clients wait for a service.
func TestAdviceWithNoPlacementIsRefusedAtOnce(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	rpc.SetRetry(in.Node, rpc.Retry{For: time.Hour})
	c := placements.New(in.Node)
	t.Cleanup(func() { c.Close() })

	done := make(chan error, 1)
	go func() {
		_, err := c.Advise(t.Context(), "worker", "r")
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, placements.ErrUnreachable)
	case <-time.After(10 * time.Second):
		t.Fatal("advice waited for a placement node")
	}
}

// A placement no node is known to run yet is waited for by the node's retry, as a
// client of any service waits: a report and an ask made before one is found reach it
// once it is.
func TestAClientWaitsForAPlacementNotYetFound(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	rpc.SetRetry(in, rpc.Retry{For: 30 * time.Second})
	c := placements.New(in.Node)
	t.Cleanup(func() { c.Close() })

	reported, asked := make(chan error, 1), make(chan error, 1)
	go func() {
		reported <- rpctest.Sent(t, func() error { return c.Update(ctx, "worker", placements.Report{Room: 0.5}) })
	}()
	go func() {
		asked <- rpctest.Sent(t, func() error {
			_, _, err := c.Provision(ctx, "worker", "r")
			return err
		})
	}()
	m := servicetest.New(t, mn, in)
	mock := placementtest.Serve(t, m)

	require.NoError(t, <-reported)
	require.NoError(t, <-asked)
	require.NotEmpty(t, mock.Updates("worker"), "a report made before placement was found never reached it")
}

// A placement node discovery still names after it went is passed over, and said
// with the reason, when it is the only one.
func TestAPlacementNodeThatWentIsSaid(t *testing.T) {
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	gone := servicetest.New(t, mn, in)
	servicetest.Gone(t, mn, in.Node, gone.Node, placements.Protocol)
	c := placements.New(in.Node)
	t.Cleanup(func() { c.Close() })

	err := c.Update(t.Context(), "worker", placements.Report{})
	require.ErrorIs(t, err, placements.ErrUnreachable)
	require.ErrorContains(t, err, gone.ID().String())
}

// A reader is told which nodes serve a resource, which of them carry it, whether it
// is one, and that an answer it keeps changed; a report and an ask reach placement.
func TestAClientReadsReportsAndAsksPlacement(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	m := servicetest.New(t, mn)
	mock := placementtest.Serve(t, m)
	other := servicetest.New(t, mn, m)
	in := servicetest.New(t, mn, m)
	c := placements.New(in.Node)
	t.Cleanup(func() { c.Close() })
	changes := &told{}
	c.Tell(changes)

	carrying := func(self *servicetest.Instance) bool {
		ok, err := rpctest.Again(t, func() (bool, error) { return c.Carrying(ctx, "proxy", "db.example.com", self.ID()) })
		require.NoError(t, err)
		return ok
	}
	require.Eventually(t, func() bool {
		_, err := c.Advise(ctx, "proxy", "db.example.com")
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	require.True(t, carrying(in), "a resource no node is advised for is carried by any")

	// TWO SOCKETS OF ONE NODE are one carrier, and the second node is not carried.
	mock.Set("proxy", "db.example.com", placements.Advice{Carriers: 1, Candidates: []placements.Candidate{
		{Peer: other.ID(), Holds: true, Room: 0.9, Port: 5432, Protocol: "postgres", Transport: "tcp"},
		{Peer: other.ID(), Holds: true, Room: 0.9, Port: 5433, Protocol: "postgres", Transport: "tcp"},
		{Peer: in.ID(), Room: 0.5},
	}})
	require.Eventually(t, func() bool { return changes.n.Load() > 0 }, 10*time.Second, 10*time.Millisecond, "the reader was never told")
	// The answer is cached on the reader's session, which ends when the network breaks
	// it, so what the reader holds is read of a run the network carried whole between
	// it and placement, made again until one was.
	for {
		faulted := mn.Faulted(in.ID(), m.ID())
		require.Eventually(t, func() bool {
			cs, err := c.Advise(ctx, "proxy", "db.example.com")
			return err == nil && len(cs) == 3
		}, 10*time.Second, 10*time.Millisecond, "a change never reached the reader")
		carried, err := rpctest.Again(t, func() ([]placements.Candidate, error) { return c.Carried(ctx, "proxy", "db.example.com") })
		require.NoError(t, err)
		require.Len(t, carried, 2)
		require.Equal(t, []int{5432, 5433}, []int{carried[0].Port, carried[1].Port})
		require.True(t, carrying(other))
		require.False(t, carrying(in))
		kept, live := c.Kept(), c.Live()
		c.Drop("proxy", "db.example.com")
		require.Zero(t, c.Kept())
		if mn.Faulted(in.ID(), m.ID()) == faulted {
			require.Equal(t, 1, kept)
			require.Equal(t, 1, live)
			break
		}
	}

	mock.SetListeners(in.ID(), placements.Listener{Project: "shop", Environment: "prod", Scope: []string{"eu"}, Name: "db"})
	require.Eventually(t, func() bool {
		ls, err := c.Listeners(ctx)
		return err == nil && len(ls) == 1 && ls[0].Name == "db" && ls[0].Scope[0] == "eu"
	}, 10*time.Second, 10*time.Millisecond)

	report := placements.Report{Room: 0.5, Handling: 2, Addresses: []string{"203.0.113.7"},
		Placements: []placements.Placement{{Resource: "db.example.com", Port: 5432, Protocol: "postgres", Transport: "tcp"}}}
	require.NoError(t, rpctest.Sent(t, func() error { return c.Update(ctx, "proxy", report) }))
	got := mock.Updates("proxy")[0]
	require.Equal(t, uint64(2), got.GetHandling())
	require.Equal(t, uint32(5432), got.GetPlacements()[0].GetPort())
	allowed, err := rpctest.Again(t, func() (bool, error) {
		ok, _, err := c.Provision(ctx, "proxy", "db.example.com")
		return ok, err
	})
	require.NoError(t, err)
	require.True(t, allowed)
}

// reported is what a reporting service says, counting the times it was asked.
type reported struct{ asked atomic.Int64 }

func (r *reported) Report() placements.Report {
	r.asked.Add(1)
	return placements.Report{Room: 1, Placements: []placements.Placement{{Resource: "r"}}}
}

// A reporting service reports at once and on its interval, answers placement's
// collector meanwhile, and stops both when its context ends.
func TestAServiceReportsUntilItStops(t *testing.T) {
	mn := peertest.Net(t)
	m := servicetest.New(t, mn)
	mock := placementtest.Serve(t, m)
	in := servicetest.New(t, mn, m)
	c := placements.New(in.Node)
	t.Cleanup(func() { c.Close() })
	servicetest.Finds(t, in.Node, placements.Protocol, m.ID())

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Reporting(ctx, "worker", 20*time.Millisecond, &reported{})
	}()
	require.Eventually(t, func() bool { return len(mock.Updates("worker")) >= 2 }, 10*time.Second, 10*time.Millisecond, "the service did not report on its interval")

	gc := servicetest.New(t, mn, in)
	conn, err := rpc.NewClient(gc.Host(), in.ID(), placements.HeldProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	h := heldv1connect.NewHeldServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	res, err := rpctest.Again(t, func() (*connect.Response[heldv1.PlacementsResponse], error) {
		return h.Placements(t.Context(), connect.NewRequest(&heldv1.PlacementsRequest{Service: "worker"}))
	})
	require.NoError(t, err)
	require.Equal(t, "r", res.Msg.GetPlacements()[0].GetResource())

	stop()
	<-done
	_, err = h.Placements(t.Context(), connect.NewRequest(&heldv1.PlacementsRequest{Service: "worker"}))
	require.Error(t, err, "a service that stopped reporting still answers the collector")
}
