package primitives

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	primitivesclient "github.com/taubyte/tau/services/primitives/client"
)

// A workflow's steps are queues. A step claims its run's item, hands it on to the next
// step's queue and acknowledges it; these drive two steps by hand, as the worker does.

// begin starts a run of id at the first step, as a function's workflow.start does.
func begin(t *testing.T, tier *Tier, first invoke.Grant, id string) {
	t.Helper()
	require.NoError(t, tier.Start(t.Context(), first, id, []byte("an order")))
}

// stepped is one step: the item from holds, handed on to to and acknowledged.
func stepped(t *testing.T, tier *Tier, from, to invoke.Grant) primitivesclient.Delivery {
	t.Helper()
	claimed, err := tier.Claim(t.Context(), from, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	item := claimed[0]
	require.NoError(t, tier.HandOn(t.Context(), to, item, item.Data))
	require.NoError(t, tier.Settle(t.Context(), from, item, true))
	return item
}

func TestARestartAfterItsWindowRunsEveryStep(t *testing.T) {
	h := starting(t)
	tier := h.Local()
	first, second := grantFor(jobsID), grantFor(deadID)

	begin(t, tier, first, "order-42")
	stepped(t, tier, first, second)
	finished(t, tier, second)

	h.clock.advance(rpc.RetryOf(h.server.h.Peer()).Defaults().For + time.Second)
	begin(t, tier, first, "order-42")
	require.EqualValues(t, 1, outstanding(t, tier, first), "the restart did not run the first step")
	stepped(t, tier, first, second)
	require.EqualValues(t, 1, outstanding(t, tier, second), "the restart ran its first step and not its second: half a run")
}

func TestAStartRepeatedWithinItsWindowIsOneRun(t *testing.T) {
	h := starting(t)
	tier := h.Local()
	first, second := grantFor(jobsID), grantFor(deadID)

	begin(t, tier, first, "order-42")
	begin(t, tier, first, "order-42")
	require.EqualValues(t, 1, outstanding(t, tier, first), "a start asked again while its run waited was a second run")
	stepped(t, tier, first, second)

	h.clock.advance(rpc.RetryOf(h.server.h.Peer()).Defaults().For - time.Second)
	begin(t, tier, first, "order-42")
	require.Zero(t, outstanding(t, tier, first), "a start asked again inside its window ran the first step again")
	require.EqualValues(t, 1, outstanding(t, tier, second))
}

// A fire whose acknowledgement did not land is delivered again, and by then its run
// may have finished every step.
func TestAFireRedeliveredAfterItsRunFinishedIsOneRun(t *testing.T) {
	s := beginning(jobsID)
	h, _ := primed(t, s, at(2, 30))
	held, item := claimedFire(t, h, s, at(3, 0))
	tier := h.Local()
	first, second := grantFor(jobsID), grantFor(deadID)

	lost := item
	lost.Token = "an acknowledgement that did not land"
	h.crons.run(t.Context(), held, s, lost)
	stepped(t, tier, first, second)
	finished(t, tier, second)

	require.NoError(t, held.Nack(item))
	h.clock.set(at(2, 30).Add(fireRetry + time.Second))
	again, err := held.Claim()
	require.NoError(t, err)
	h.crons.run(t.Context(), held, s, again)

	require.Zero(t, outstanding(t, tier, first), "the redelivered fire ran the first step again")
	require.Zero(t, outstanding(t, tier, second), "the redelivered fire ran the second step again")
}

// Two runs of one id at once are two runs in every step, the later one never taken
// for the earlier.
func TestARunStartedWhileAnEarlierOneIsInTheNextStepRunsThere(t *testing.T) {
	h := starting(t)
	tier := h.Local()
	first, second := grantFor(jobsID), grantFor(deadID)

	begin(t, tier, first, "order-42")
	stepped(t, tier, first, second)

	h.clock.advance(rpc.RetryOf(h.server.h.Peer()).Defaults().For + time.Second)
	begin(t, tier, first, "order-42")
	stepped(t, tier, first, second)
	require.EqualValues(t, 2, outstanding(t, tier, second), "a later run's hand-off was taken for the earlier run still there")
	one, two := finished(t, tier, second), finished(t, tier, second)
	require.NotEqual(t, one.Run, two.Run)
}
