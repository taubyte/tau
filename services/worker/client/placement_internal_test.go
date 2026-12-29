package client

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
)

func TestOnlyAnUnreachableNodeIsRetried(t *testing.T) {
	type testCase struct {
		name    string
		err     error
		retried bool
	}
	for _, c := range []testCase{
		{"no route", errors.New("no route to peer"), true},
		{"stream reset", errors.New("stream reset"), true},
		{"an answer lost after the call went", connect.NewError(connect.CodeUnavailable, errors.New("stream reset")), false},

		{"the deployment is missing a tier", ErrNoRuntime, false},
		{"missing an artifact", ErrNoArtifact, false},
		{"a target that names nothing", ErrNoTarget, false},
		{"a target its deployment does not hold", fmt.Errorf("%w: checkout", specs.ErrNotFound), false},
		{"a transformer that decided nothing", ErrNoOutcome, false},
		{"a workload that ran and failed", invoke.Ran(errors.New("wasm trap: unreachable")), false},
		{"one that ran, and what it called had no room", invoke.Ran(invoke.ErrAtCapacity), false},
		{"the tier is not registered", invoke.ErrNoRuntime, false},
		{"the caller gave up", context.Canceled, false},
		{"the budget is spent", context.DeadlineExceeded, false},
		{"the budget ran out on the node", Unwire(connect.NewWireError(connect.CodeDeadlineExceeded, errors.New("wasm: calling handle: context deadline exceeded"))), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.retried, unreachable(c.err))
		})
	}
}

// A peer is asked over one node client, kept and reused, and Close lets go of it:
// after it, nobody is reached, not even through a client already held.
func TestAPeersNodeIsKeptAndCloseLetsGoOfIt(t *testing.T) {
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	other := servicetest.New(t, mn, in)
	w, err := New(in.Node)
	require.NoError(t, err)

	first, err := w.nodeFor(other.ID())
	require.NoError(t, err)
	again, err := w.nodeFor(other.ID())
	require.NoError(t, err)
	require.Same(t, first, again)

	require.NoError(t, w.Close())
	_, err = w.nodeFor(other.ID())
	require.ErrorIs(t, err, errClosed)
}
