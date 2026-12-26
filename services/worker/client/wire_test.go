package client

import (
	"context"
	"errors"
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
