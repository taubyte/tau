package wasm_test

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/wasm"
)

// trap is the fixture whose `handle` and `resolve` each trap.
func trap(t *testing.T) []byte {
	t.Helper()
	code, err := os.ReadFile("fixtures/trap.wasm")
	require.NoError(t, err, "run `wasm-tools parse trap.wat -o trap.wasm` in fixtures")
	return code
}

func trapSpec() invoke.Spec {
	return invoke.Spec{
		Runtime: wasm.Name, Name: "shop/prod/function/trap", Revision: "rev1",
		Artifact: "bafytrap", Timeout: 10 * time.Second,
	}
}

func pooled(t *testing.T, r *wasm.Runtime) *invoke.Pool {
	t.Helper()
	pool, err := invoke.NewPool(invoke.WithRuntime(r))
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	return pool
}

// A GUEST THAT TRAPPED RAN, handed its request by the pool or asked a question on an
// instance of its own.
func TestAGuestThatTrappedRan(t *testing.T) {
	_, err := pooled(t, tier(t, trap(t))).Do(t.Context(), trapSpec(), &invoke.Request{Method: "GET", Path: "/"})
	require.ErrorIs(t, err, invoke.ErrRan)
	require.ErrorContains(t, err, "calling handle")

	resolver := trapSpec()
	resolver.Settings = map[string]string{wasm.SettingImplements: wasm.WorldDNSResolver}
	_, err = tier(t, trap(t)).Resolve(t.Context(), resolver, invoke.Question{Name: "geo.example.com", Type: "A"})
	require.ErrorIs(t, err, invoke.ErrRan)
	require.ErrorContains(t, err, "asking "+resolver.Name)
}

// A component that was never entered ran nothing: one that could not be fetched, or
// one asked a question its world does not answer.
func TestAComponentNeverEnteredRanNothing(t *testing.T) {
	missing, err := wasm.New(&store{err: errors.New("no provider for that cid")}, node{})
	require.NoError(t, err)
	t.Cleanup(func() { missing.Close() })
	_, err = pooled(t, missing).Do(t.Context(), trapSpec(), &invoke.Request{})
	require.ErrorContains(t, err, "no provider for that cid")
	require.NotErrorIs(t, err, invoke.ErrRan)

	_, err = tier(t, trap(t)).Resolve(t.Context(), trapSpec(), invoke.Question{Name: "geo.example.com", Type: "A"})
	require.ErrorIs(t, err, wasm.ErrUnsupportedWorld)
	require.NotErrorIs(t, err, invoke.ErrRan)
}
