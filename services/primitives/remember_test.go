package primitives

import (
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	primitivesclient "github.com/taubyte/tau/services/primitives/client"
)

// A consumer handing an id on gives its own delivery's horizon, and the queue it hands
// to holds the id past its ack until then, and for as long again as a client keeps
// retrying.

// finished claims the one item to holds and acknowledges it.
func finished(t *testing.T, seam primitivesclient.Consumers, to invoke.Grant) primitivesclient.Delivery {
	t.Helper()
	claimed, err := seam.Claim(t.Context(), to, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.NoError(t, seam.Settle(t.Context(), to, claimed[0], true))
	return claimed[0]
}

// outstanding is what the queue at holds, ready or claimed.
func outstanding(t *testing.T, seam primitivesclient.Consumers, at invoke.Grant) uint64 {
	t.Helper()
	depth, err := seam.Depth(t.Context(), at)
	require.NoError(t, err)
	return depth.Ready + depth.Claimed
}

// from is a delivery of id that can come back until horizon, to hand on.
func from(id string, horizon time.Time) primitivesclient.Delivery {
	return primitivesclient.Delivery{ID: id, Horizon: horizon}
}

func TestAnIdHandedOnIsHeldUntilItsHorizonAndTheRetryBound(t *testing.T) {
	h := starting(t)
	tier := h.Local()
	ctx := t.Context()
	jobs := grantFor(jobsID)
	horizon := h.clock.now().Add(time.Minute)
	slack := rpc.RetryOf(h.server.h.Peer()).Defaults().For

	require.NoError(t, tier.HandOn(ctx, jobs, from("run-42", horizon), []byte("x")))
	finished(t, tier, jobs)

	h.clock.set(horizon.Add(slack - time.Second))
	require.NoError(t, tier.HandOn(ctx, jobs, from("run-42", horizon), []byte("x")))
	require.Zero(t, outstanding(t, tier, jobs), "a finished run was handed on again inside its window")

	h.clock.set(horizon.Add(slack))
	require.NoError(t, tier.Send(ctx, jobs, "run-42", []byte("x")))
	require.EqualValues(t, 1, outstanding(t, tier, jobs), "the id was never forgotten")
}

func TestASendWithNoHorizonIsNewAgainOnceAcked(t *testing.T) {
	h := starting(t)
	tier := h.Local()
	jobs := grantFor(jobsID)

	require.NoError(t, tier.Send(t.Context(), jobs, "job-1", []byte("x")))
	finished(t, tier, jobs)
	require.NoError(t, tier.Send(t.Context(), jobs, "job-1", []byte("x")))
	require.EqualValues(t, 1, outstanding(t, tier, jobs))
}

func TestTheLifecyclePassForgetsAnIdOnceItsTimeHasCome(t *testing.T) {
	h := starting(t)
	tier := h.Local()
	ctx := t.Context()
	jobs := grantFor(jobsID)

	require.NoError(t, tier.HandOn(ctx, jobs, from("run-42", h.clock.now()), []byte("x")))
	finished(t, tier, jobs)
	require.NoError(t, tier.Start(ctx, jobs, "order-42", []byte("x")))
	cluster, err := h.consensus()
	require.NoError(t, err)
	held := func(segment string) int {
		keys, err := cluster.Keys("queue/")
		require.NoError(t, err)
		n := 0
		for _, key := range keys {
			if strings.Contains(key, segment) {
				n++
			}
		}
		return n
	}
	require.Equal(t, 1, held("/done/"))
	require.Equal(t, 1, held("/started/"))

	h.clock.advance(time.Hour)
	h.cycle(ctx)
	require.Zero(t, held("/done/"), "the lifecycle pass kept an id past its time")
	require.Zero(t, held("/started/"), "the lifecycle pass kept a start past its window")
}

func TestAHandOnCrossesTheWireWithItsRunAndHorizon(t *testing.T) {
	client, _ := wired(t)
	ctx := t.Context()
	jobs, other := grantFor(jobsID), grantFor(deadID)

	require.NoError(t, client.Start(ctx, jobs, "order-1", []byte("x")))
	claimed, err := client.Claim(ctx, jobs, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	item := claimed[0]
	require.True(t, item.Horizon.After(item.Deadline), "a delivery with attempts left came back with no horizon past its claim")
	require.NotZero(t, item.Run, "a start came back across the wire with no run")

	require.NoError(t, client.HandOn(ctx, other, item, []byte("y")))
	handed := finished(t, client, other)
	require.Equal(t, item.Run, handed.Run, "the run did not cross the wire")
	require.NoError(t, client.HandOn(ctx, other, item, []byte("y")))
	require.Zero(t, outstanding(t, client, other), "the horizon did not cross the wire")
}

func TestAStartCrossesTheWireAsAStart(t *testing.T) {
	client, _ := wired(t)
	ctx := t.Context()
	jobs := grantFor(jobsID)

	require.NoError(t, client.Start(ctx, jobs, "order-1", []byte("x")))
	finished(t, client, jobs)
	require.NoError(t, client.Start(ctx, jobs, "order-1", []byte("x")))
	require.Zero(t, outstanding(t, client, jobs), "a start asked again across the wire was a second run")
}

func TestAHandOnOffTheLeaderKeepsItsHorizon(t *testing.T) {
	n := newNetwork(t)
	writer := startingIn(t, n, newCluster())
	follows := newCluster()
	follower := startingIn(t, n, follows)
	follows.follow(writer.host.ID())
	ctx := t.Context()
	jobs := grantFor(jobsID)
	horizon := writer.clock.now().Add(time.Hour)

	require.NoError(t, follower.Local().HandOn(ctx, jobs, from("run-1", horizon), []byte("x")))
	finished(t, writer.Local(), jobs)
	require.NoError(t, follower.Local().HandOn(ctx, jobs, from("run-1", horizon), []byte("x")))
	require.Zero(t, outstanding(t, writer.Local(), jobs), "the horizon was lost on the way to the writer")

	client, err := primitivesclient.New(writer.in).At(follower.host.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	require.NoError(t, client.HandOn(ctx, jobs, from("run-2", horizon), []byte("x")))
	finished(t, writer.Local(), jobs)
	require.NoError(t, client.HandOn(ctx, jobs, from("run-2", horizon), []byte("x")))
	require.Zero(t, outstanding(t, writer.Local(), jobs), "the horizon was lost on its way through the follower")
}

func TestAStartOffTheLeaderIsAStartThere(t *testing.T) {
	n := newNetwork(t)
	writer := startingIn(t, n, newCluster())
	follows := newCluster()
	follower := startingIn(t, n, follows)
	follows.follow(writer.host.ID())
	ctx := t.Context()
	jobs := grantFor(jobsID)

	require.NoError(t, follower.Local().Start(ctx, jobs, "order-1", []byte("x")))
	first := finished(t, writer.Local(), jobs)
	require.NotZero(t, first.Run, "a start sent on from a follower was no start")
	require.NoError(t, follower.Local().Start(ctx, jobs, "order-1", []byte("x")))
	require.Zero(t, outstanding(t, writer.Local(), jobs), "a start sent on again inside its window was a second run")

	client, err := primitivesclient.New(writer.in).At(follower.host.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	require.NoError(t, client.Start(ctx, jobs, "order-2", []byte("x")))
	require.NotZero(t, finished(t, writer.Local(), jobs).Run, "a start through the follower was no start")
}

func TestAHandOnNamingNothingIsRefusedByTheTier(t *testing.T) {
	tier := starting(t).Local()
	require.Error(t, tier.HandOn(t.Context(), invoke.Grant{Handle: "not a handle"}, from("run-1", time.Now()), nil))
}

// Only the status crosses the wire, and it is one several refusals share, so the
// caller far off is told by the sentence.
func TestAStartNamingARunIsRefused(t *testing.T) {
	client, _, h := wiredFrom(t, newNetwork(t))
	named := primitivesclient.Sending{ID: "order-1", Run: 3, Start: true}

	require.ErrorIs(t, h.Local().enqueue(t.Context(), grantFor(jobsID), named), ErrStartWithRun)

	err := rpctest.Sent(t, func() error { return client.Enqueue(t.Context(), grantFor(jobsID), named) })
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.ErrorContains(t, err, ErrStartWithRun.Error())
	require.Zero(t, outstanding(t, h.Local(), grantFor(jobsID)), "a refused start queued its item")
}
