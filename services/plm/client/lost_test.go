package client

import (
	"errors"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
)

// A RETRY WHOSE REFUSAL BROKE ON ITS WAY BACK IS SENT ONCE, being a write that carries
// no id: the pool moves past a peer that answered Unavailable, and a refusal whose body
// was lost on the way back is not one.
func TestARetryWhoseRefusalBrokeOnItsWayBackIsSentOnce(t *testing.T) {
	mn := newMocknet(t)
	var asked atomic.Int32
	refusing := func(string) error {
		asked.Add(1)
		return connect.NewError(connect.CodeAborted, errors.New("not now"))
	}
	first := serveBuild(t, mn, &fakeBuild{retry: refusing})
	second := serveBuild(t, mn, &fakeBuild{retry: refusing})
	lossy := rpctest.Lose(newHost(t, mn), Protocol)
	builds := buildsOver(t, lossy, first.ID(), second.ID())

	lossy.Next()
	err := builds.Retry(t.Context(), "job-1")
	require.True(t, rpc.Lost(err), "%v", err)
	require.NotEqual(t, connect.CodeUnavailable, connect.CodeOf(err), "a lost refusal is one the pool sends on: %v", err)
	require.NotErrorIs(t, err, ErrNoBackend)
	require.EqualValues(t, 1, asked.Load(), "a write carrying no id was sent again")
	require.Equal(t, 1, lossy.Lost())
}
