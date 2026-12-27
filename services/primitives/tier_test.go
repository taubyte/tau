package primitives

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
)

// A GRANT WITH NO ADDRESS IN IT is refused at the door by the tier, as by the client,
// before anything is asked of a store or a stream.
func TestAGrantThatNamesNothingIsRefusedByTheTier(t *testing.T) {
	ctx := t.Context()
	tier := starting(t).Local()
	bad := invoke.Grant{Handle: "not-a-handle"}

	require.ErrorIs(t, tier.Send(ctx, bad, "1", nil), ErrNoID)
	_, err := tier.Claim(ctx, bad, 1)
	require.ErrorIs(t, err, ErrNoID)
	require.ErrorIs(t, tier.Settle(ctx, bad, Delivery{}, true), ErrNoID)
	_, err = tier.Depth(ctx, bad)
	require.ErrorIs(t, err, ErrNoID)
	_, err = tier.Append(ctx, bad, "bad", nil)
	require.ErrorIs(t, err, ErrNoID)
	_, err = tier.Read(ctx, bad, "", 1)
	require.ErrorIs(t, err, ErrNoID)
}

func TestAClosedServiceWaitsForNoLeader(t *testing.T) {
	h := starting(t)
	require.NoError(t, h.WaitForLeader(t.Context()))
	require.NoError(t, h.Close())
	require.ErrorIs(t, h.WaitForLeader(t.Context()), ErrClosed)

	waiting := starting(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	waiting.formMu.Lock()
	formed := waiting.forming
	waiting.forming = make(chan struct{})
	waiting.formMu.Unlock()
	require.ErrorIs(t, waiting.WaitForLeader(ctx), context.Canceled, "a group still forming is waited for only as long as the caller waits")
	waiting.formMu.Lock()
	waiting.forming = formed
	waiting.formMu.Unlock()
}
