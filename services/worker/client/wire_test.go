package client

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

func TestTheCodeTable(t *testing.T) {
	type testCase struct {
		err  error
		want connect.Code
	}
	for _, c := range []testCase{
		{ErrNoTarget, connect.CodeInvalidArgument},
		{manifests.ErrNotPublished, connect.CodeNotFound},
		{manifests.ErrNoObject, connect.CodeNotFound},
		{specs.ErrNotFound, connect.CodeNotFound},
		{ErrNoRuntime, connect.CodeFailedPrecondition},
		{ErrAmbiguous, connect.CodeFailedPrecondition},
		{ErrNoArtifact, connect.CodeFailedPrecondition},
		{invoke.ErrNoRuntime, connect.CodeFailedPrecondition},
		{invoke.ErrAtCapacity, connect.CodeResourceExhausted},
		{context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{invoke.ErrRan, connect.CodeInternal},
		{ErrNoOutcome, connect.CodeInternal},
		{manifests.ErrMalformedPointer, connect.CodeDataLoss},
		{specs.ErrBadIndex, connect.CodeDataLoss},
		{specs.ErrNoObject, connect.CodeDataLoss},
		{specs.ErrNoID, connect.CodeDataLoss},
		{context.Canceled, connect.CodeUnavailable},
	} {
		wired := Wire(c.err)
		require.Equal(t, c.want, connect.CodeOf(wired), "%v", c.err)
		if c.want != connect.CodeUnavailable && c.want != connect.CodeDeadlineExceeded {
			require.ErrorIs(t, Unwire(wired), c.err, "%v comes back as itself", c.err)
		}
	}
}

// received is what a caller is handed for what a node wired: its code and its message,
// sent by the node.
func received(wired error) error {
	var cerr *connect.Error
	if !errors.As(wired, &cerr) {
		return wired
	}
	return connect.NewWireError(cerr.Code(), errors.New(cerr.Message()))
}

// A WORKLOAD THAT RAN AND FAILED IS NEVER UNAVAILABLE, whatever its failure wraps: what
// it called may have had no room, and it ran. Its caller hears that it ran, even
// beneath another message. Only its deadline keeps a code of its own.
func TestAFailureOfAWorkloadThatRanIsNeverUnavailable(t *testing.T) {
	trap := invoke.Ran(errors.New("wasm trap: unreachable"))
	require.Equal(t, connect.CodeInternal, connect.CodeOf(Wire(trap)))
	require.ErrorIs(t, Unwire(received(Wire(trap))), invoke.ErrRan)

	full := invoke.Ran(fmt.Errorf("calling the next function: %w", invoke.ErrAtCapacity))
	require.Equal(t, connect.CodeInternal, connect.CodeOf(Wire(full)))

	beneath := fmt.Errorf("admit: the validator could not be run: %w", trap)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(Wire(beneath)))
	require.ErrorIs(t, Unwire(received(Wire(beneath))), invoke.ErrRan)

	late := invoke.Ran(fmt.Errorf("wasm: calling handle: %w", context.DeadlineExceeded))
	require.Equal(t, connect.CodeDeadlineExceeded, connect.CodeOf(Wire(late)))

	undecided := Unwire(received(connect.NewError(connect.CodeInternal, ErrNoOutcome)))
	require.ErrorIs(t, undecided, ErrNoOutcome, "a workload that decided nothing keeps its own name")

	made := connect.NewError(connect.CodeInternal, errors.New("unmarshal: truncated"))
	require.NotErrorIs(t, Unwire(made), invoke.ErrRan, "an Internal this side made is not the node saying it ran")
}

// A DEADLINE SPENT ON THE NODE comes back as a spent deadline, whether it ran out while
// the workload ran or before: either way no other node has the budget left.
func TestADeadlineSpentOnTheNodeComesBackAsOne(t *testing.T) {
	late := invoke.Ran(fmt.Errorf("wasm: calling handle: %w", context.DeadlineExceeded))
	require.ErrorIs(t, Unwire(received(Wire(late))), context.DeadlineExceeded)
	require.ErrorIs(t, Unwire(received(Wire(context.DeadlineExceeded))), context.DeadlineExceeded)
}

// A status this package did not build passes through rather than being forced into a
// sentinel it does not mean.
func TestAStatusNobodyBuiltPassesThrough(t *testing.T) {
	plain := errors.New("no route to peer")
	require.Equal(t, plain, Unwire(plain))
	require.Equal(t, connect.CodeUnavailable,
		connect.CodeOf(Unwire(connect.NewError(connect.CodeUnavailable, errors.New("something else")))))
}

func TestHeadersCrossBothWays(t *testing.T) {
	require.Nil(t, HeadersOf(nil), "no headers is nil rather than an empty map")
	require.Nil(t, HeadersWire(nil))
	in := map[string][]string{"Accept": {"application/json", "text/plain"}}
	require.Equal(t, in, HeadersOf(HeadersWire(in)))
	require.Equal(t, in, HeadersOf(map[string]*workerv1.Headers{"Accept": {Values: []string{"application/json", "text/plain"}}}))
}

func TestTargetsConnectionsAndCronsCrossWhole(t *testing.T) {
	at := Target{Project: "shop", Environment: "prod", Scope: []string{"billing"}, Kind: "function", Name: "nightly"}
	require.Equal(t, at, TargetOf(TargetWire(at)))

	conn := &invoke.Connection{Source: "1.2.3.4:5", Host: "db.shop", Protocol: "postgres", Transport: "tcp", ServerName: "db"}
	require.Equal(t, conn, ConnectionOf(ConnectionWire(conn)))
	require.Equal(t, &invoke.Connection{}, ConnectionOf(ConnectionWire(nil)), "no connection is an empty one")

	s := Schedule{
		Handle: "shop/prod/c", ID: "c", Name: "nightly", Scope: []string{"billing"}, Path: "/billing/nightly",
		Spec: "0 3 * * *", Timezone: "Europe/Paris", OnOverlap: "skip", Jitter: 2 * time.Second,
		Fires:   []Callee{{Address: at, Handle: "shop/prod/f"}},
		Starts:  []invoke.Grant{{Kind: "queue", Label: "steps", Handle: "shop/prod/q", Ops: []string{"send"}, Settings: map[string]string{"k": "v"}}},
		Refused: "no",
	}
	require.Equal(t, s, CronOf(CronWire(s)))
}
