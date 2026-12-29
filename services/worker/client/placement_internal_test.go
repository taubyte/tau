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

		{"a node with no room", invoke.ErrAtCapacity, true},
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

// WHAT A NODE ANSWERS IS DECIDED AS IT WOULD BE HERE: each failure unreachable names
// comes back off the wire, which carries only a code and words, as itself. A node
// with no room is passed over, and one whose workload ran is the answer.
func TestWhatANodeAnswersIsDecidedAsItWouldBeHere(t *testing.T) {
	type testCase struct {
		name string
		err  error
		is   error
	}
	for _, c := range []testCase{
		{"no room", invoke.ErrAtCapacity, invoke.ErrAtCapacity},
		{"a target that names nothing", fmt.Errorf("%w: checkout implements %q rather than a router", ErrNoTarget, "handler"), ErrNoTarget},
		{"a target its deployment does not hold", fmt.Errorf("%w: checkout", specs.ErrNotFound), specs.ErrNotFound},
		{"nothing runs the kind", ErrNoRuntime, ErrNoRuntime},
		{"more than one tier", ErrAmbiguous, ErrAmbiguous},
		{"no artifact", ErrNoArtifact, ErrNoArtifact},
		{"the tier is not registered", fmt.Errorf("%w: %q", invoke.ErrNoRuntime, "oci"), invoke.ErrNoRuntime},
		{"a transformer that decided nothing", ErrNoOutcome, ErrNoOutcome},
		{"a workload that ran and failed", invoke.Ran(errors.New("wasm trap: unreachable")), invoke.ErrRan},
		{"the budget is spent", context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			back := Unwire(received(Wire(c.err)))
			require.ErrorIs(t, back, c.is)
			require.Equal(t, unreachable(c.err), unreachable(back))
		})
	}

	// A node whose call was cancelled before it ran any of it ran nothing.
	require.True(t, unreachable(Unwire(received(Wire(context.Canceled)))))

	require.Equal(t, invoke.ErrAtCapacity.Error(), Unwire(received(Wire(invoke.ErrAtCapacity))).Error(), "the node's words, once")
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
