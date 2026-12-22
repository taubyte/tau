package control

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
)

// vaultKey is where the vault keeps one secret, as vaulttest.Vault.Held names it.
func vaultKey(project, environment, name string) string {
	return project + "/" + environment + "/" + name
}

func secret(name string) *controlv1.Secret {
	return &controlv1.Secret{Project: testProject, Environment: "production", Name: name}
}

func setting(name, value string) *controlv1.SetSecretRequest {
	return &controlv1.SetSecretRequest{Secret: secret(name), Value: []byte(value)}
}

var production = &controlv1.Scope{Project: testProject, Environment: "production"}

func TestASecretIsSetListedAndUnset(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)

	_, err := h.secrets.Set(t.Context(), as(testToken, setting("DATABASE_URL", "postgres://x")))
	require.NoError(t, err)
	require.Equal(t, "postgres://x", v.Held()[vaultKey(testProject, "production", "DATABASE_URL")])

	names, err := h.secrets.List(t.Context(), as(testToken, production))
	require.NoError(t, err)
	require.Equal(t, []string{"DATABASE_URL"}, names.Msg.GetNames())

	_, err = h.secrets.Unset(t.Context(), as(testToken, secret("DATABASE_URL")))
	require.NoError(t, err)
	require.Empty(t, v.Held())

	// Unsetting what is not there succeeds: the caller wanted it gone and it is.
	_, err = h.secrets.Unset(t.Context(), as(testToken, secret("DATABASE_URL")))
	require.NoError(t, err)
}

func TestAnEnvironmentWithNothingSetListsNothing(t *testing.T) {
	h := newHarness(t, Config{})
	h.vaulted(t)
	names, err := h.secrets.List(t.Context(), as(testToken, production))
	require.NoError(t, err)
	require.Empty(t, names.Msg.GetNames())
}

func TestAListingCarriesNoValue(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)
	v.Hold(testProject, "production", "STRIPE", "sk_live_dontleakme")

	names, err := h.secrets.List(t.Context(), as(testToken, production))
	require.NoError(t, err)
	require.Equal(t, []string{"STRIPE"}, names.Msg.GetNames())
	require.NotContains(t, names.Msg.String(), "sk_live")
}

func TestOnlyAContributorKeepsSecrets(t *testing.T) {
	for _, role := range []authclient.Role{authclient.None, authclient.Viewer} {
		h := newHarness(t, Config{})
		v := h.vaulted(t)
		h.links.Grant(testProject, testUser, role)

		_, err := h.secrets.List(t.Context(), as(testToken, production))
		require.Equal(t, connect.CodeNotFound, codeOf(err), role.String())
		_, err = h.secrets.Set(t.Context(), as(testToken, setting("TOKEN", "v")))
		require.Equal(t, connect.CodeNotFound, codeOf(err), role.String())
		_, err = h.secrets.Unset(t.Context(), as(testToken, secret("TOKEN")))
		require.Equal(t, connect.CodeNotFound, codeOf(err), role.String())
		require.Empty(t, v.Held(), "a denied caller wrote nothing")
	}

	h := newHarness(t, Config{})
	v := h.vaulted(t)
	h.links.Grant(testProject, testUser, authclient.Contributor)
	_, err := h.secrets.Set(t.Context(), as(testToken, setting("TOKEN", "v")))
	require.NoError(t, err)
	require.Len(t, v.Held(), 1)
}

func TestAStrangerLearnsNothingOfAProject(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)
	v.Hold(testProject, "production", "STRIPE", "sk")

	_, err := h.secrets.List(t.Context(), as(strangerTok, production))
	require.Equal(t, connect.CodeNotFound, codeOf(err))
	_, err = h.secrets.List(t.Context(), as(testToken, &controlv1.Scope{Project: otherProject, Environment: "production"}))
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a project nobody granted is the same not found")
}

func TestAValueIsBoundedExactlyAtItsCap(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)

	_, err := h.secrets.Set(t.Context(), as(testToken, &controlv1.SetSecretRequest{Secret: secret("BIG"), Value: bytes.Repeat([]byte("a"), maxSecretValue+1)}))
	require.Equal(t, connect.CodeResourceExhausted, codeOf(err))
	require.Empty(t, v.Held())

	_, err = h.secrets.Set(t.Context(), as(testToken, &controlv1.SetSecretRequest{Secret: secret("BIG"), Value: bytes.Repeat([]byte("a"), maxSecretValue)}))
	require.NoError(t, err, "the limit is the limit rather than approximately it")

	// A body past what any secret is never reaches the handler.
	_, err = h.secrets.Set(t.Context(), as(testToken, &controlv1.SetSecretRequest{Secret: secret("HUGE"), Value: bytes.Repeat([]byte("a"), 4*maxSecretValue)}))
	require.Equal(t, connect.CodeResourceExhausted, codeOf(err))
}

func TestAnIDACallerChoosesIsBounded(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)
	long := strings.Repeat("n", maxIDLength+1)

	for _, at := range []*controlv1.Secret{
		{Project: testProject, Environment: long, Name: "A"},
		{Project: testProject, Environment: "production", Name: long},
		{Project: testProject, Environment: "", Name: "A"},
		{Project: "", Environment: "production", Name: "A"},
	} {
		_, err := h.secrets.Set(t.Context(), as(testToken, &controlv1.SetSecretRequest{Secret: at, Value: []byte("v")}))
		require.Equal(t, connect.CodeNotFound, codeOf(err))
	}
	_, err := h.secrets.List(t.Context(), as(testToken, &controlv1.Scope{Project: testProject, Environment: long}))
	require.Equal(t, connect.CodeNotFound, codeOf(err))
	require.Empty(t, v.Held())
	require.Empty(t, h.links.RolesAsked(), "nothing out of bounds reaches auth")
}

func TestAVaultOutOfReachIsUnavailable(t *testing.T) {
	h := newHarness(t, Config{})
	_, err := h.secrets.Set(t.Context(), as(testToken, setting("TOKEN", "v")))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	_, err = h.secrets.List(t.Context(), as(testToken, production))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	_, err = h.secrets.Unset(t.Context(), as(testToken, secret("TOKEN")))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
}

func TestAVaultFailureDoesNotCarryItsWords(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)
	v.Fail(connect.NewError(connect.CodeUnavailable, errors.New("the swarm is unreachable")))

	_, err := h.secrets.Set(t.Context(), as(testToken, setting("TOKEN", "v")))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	require.NotContains(t, err.Error(), "swarm", "the upstream's own words do not cross")
}
