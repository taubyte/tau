package wasm_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/wasm"
)

// A real proxy authorizer refusing with what it was asked, so a host that dropped a
// field of the connection would fail.

func bouncer(t *testing.T) []byte {
	t.Helper()
	code, err := os.ReadFile("fixtures/bouncer.wasm")
	require.NoError(t, err, "run `cargo component build --release` in fixtures/bouncer")
	return code
}

func authorizing(t *testing.T) invoke.Authorizes {
	t.Helper()

	instance := start(t, tier(t, bouncer(t)), invoke.Spec{
		Name:     "edge_bouncer",
		Artifact: "bafybouncer",
		Settings: map[string]string{wasm.SettingImplements: wasm.WorldProxyAuthorizer},
	})
	as, ok := instance.(invoke.Authorizes)
	require.True(t, ok, "a started proxy authorizer authorizes")
	return as
}

func TestAProxyAuthorizerAllows(t *testing.T) {
	out, err := authorizing(t).Authorize(t.Context(), pgConn())
	require.NoError(t, err)
	require.Empty(t, out.Refused)
}

func TestAProxyAuthorizerRefusesWithWhatItWasAsked(t *testing.T) {
	conn := pgConn()
	conn.ServerName = "denied.example.com"

	out, err := authorizing(t).Authorize(t.Context(), conn)
	require.NoError(t, err)
	require.Equal(t, "203.0.113.7:51000 may not reach db.shop.example.com over postgres/tcp", out.Refused)
}

func TestAProxyAuthorizerRefusingWithNoReasonStillRefuses(t *testing.T) {
	conn := pgConn()
	conn.Protocol = "mute"

	out, err := authorizing(t).Authorize(t.Context(), conn)
	require.NoError(t, err)
	require.Equal(t, "the authorizer refused it", out.Refused)
}

func TestAProxyAuthorizerDirectsNothing(t *testing.T) {
	instance := start(t, tier(t, bouncer(t)), invoke.Spec{
		Name:     "edge_bouncer",
		Artifact: "bafybouncer",
		Settings: map[string]string{wasm.SettingImplements: wasm.WorldProxyAuthorizer},
	})

	as, ok := instance.(invoke.Directs)
	require.True(t, ok)
	_, err := as.Direct(t.Context(), pgConn(), []byte("anything"))
	require.ErrorIs(t, err, wasm.ErrUnsupportedWorld)
}
