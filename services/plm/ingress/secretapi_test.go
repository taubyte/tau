package ingress

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	auth "github.com/taubyte/tau/services/auth/client"
)

// vaultKey is where the vault keeps one secret, as vaulttest.Vault.Held names it.
func vaultKey(project, environment, name string) string {
	return project + "/" + environment + "/" + name
}

func withBody(r *http.Request, body []byte) *http.Request {
	r.Body = http.NoBody
	if body != nil {
		r.Body = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body)).Body
	}
	return r
}

const secretPath = "/secrets/" + testProject + "/production"

func TestASecretIsSetListedAndDeleted(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)

	w := h.do(t, withBody(authed(http.MethodPut, secretPath+"/DATABASE_URL", testToken), []byte("postgres://x")))
	require.Equal(t, http.StatusNoContent, w.Code)
	require.Equal(t, "postgres://x", v.Held()[vaultKey(testProject, "production", "DATABASE_URL")])

	w = h.do(t, authed(http.MethodGet, secretPath, testToken))
	require.Equal(t, http.StatusOK, w.Code)
	var names []string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &names))
	require.Equal(t, []string{"DATABASE_URL"}, names)

	w = h.do(t, authed(http.MethodDelete, secretPath+"/DATABASE_URL", testToken))
	require.Equal(t, http.StatusNoContent, w.Code)
	require.Empty(t, v.Held())
}

func TestRotatingASecretNeedsNoPush(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)

	for _, value := range []string{"old", "new"} {
		w := h.do(t, withBody(authed(http.MethodPut, secretPath+"/TOKEN", testToken), []byte(value)))
		require.Equal(t, http.StatusNoContent, w.Code)
	}

	require.Equal(t, "new", v.Held()[vaultKey(testProject, "production", "TOKEN")])
	require.Empty(t, h.jobs.sent, "nothing was queued")
}

func TestAnEnvironmentWithNothingSetIsAnEmptyList(t *testing.T) {
	h := newHarness(t, Config{})
	h.vaulted(t)

	w := h.do(t, authed(http.MethodGet, secretPath, testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `[]`, bodyOf(t, w))
}

func TestThereIsNoRouteThatReadsASecretBack(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)
	v.Hold(testProject, "production", "STRIPE", "sk_live_dontleakme")

	w := h.do(t, authed(http.MethodGet, secretPath+"/STRIPE", testToken))
	require.Equal(t, http.StatusMethodNotAllowed, w.Code,
		"the path exists for PUT and DELETE; a GET of it must not be a read")

	// And the listing, which does exist, carries no value.
	w = h.do(t, authed(http.MethodGet, secretPath, testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, bodyOf(t, w), "sk_live")
}

func TestOnlySomebodyWhoMayPushMaySetASecret(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)
	h.links.Grant(testProject, testUser, auth.None)

	for _, r := range []*http.Request{
		authed(http.MethodGet, secretPath, testToken),
		withBody(authed(http.MethodPut, secretPath+"/TOKEN", testToken), []byte("v")),
		authed(http.MethodDelete, secretPath+"/TOKEN", testToken),
	} {
		w := h.do(t, r)
		require.Equal(t, http.StatusNotFound, w.Code, "%s %s", r.Method, r.URL.Path)
	}
	require.Empty(t, v.Held(), "a denied caller wrote nothing")
}

func TestASecretRouteWithNoCredentialIsUnauthorized(t *testing.T) {
	h := newHarness(t, Config{})
	h.vaulted(t)

	w := h.do(t, authed(http.MethodGet, secretPath, ""))
	require.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAVaultNoNodeServesIsAnUpstreamFailure(t *testing.T) {
	h := newHarness(t, Config{})

	w := h.do(t, withBody(authed(http.MethodPut, secretPath+"/TOKEN", testToken), []byte("v")))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestAnOversizedValueIsRefusedAndNotStored(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)

	w := h.do(t, withBody(authed(http.MethodPut, secretPath+"/BIG", testToken),
		bytes.Repeat([]byte("a"), maxSecretValue+1)))
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	require.Empty(t, v.Held())

	// And exactly at the cap it is accepted, so the limit is the limit rather
	// than approximately it.
	w = h.do(t, withBody(authed(http.MethodPut, secretPath+"/BIG", testToken),
		bytes.Repeat([]byte("a"), maxSecretValue)))
	require.Equal(t, http.StatusNoContent, w.Code)
}

func TestALongPathSegmentIsRefused(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)

	long := strings.Repeat("n", maxIDLength+1)

	// A long environment, on the route that has one.
	w := h.do(t, authed(http.MethodGet, "/secrets/"+testProject+"/"+long, testToken))
	require.Equal(t, http.StatusNotFound, w.Code)

	// A long secret name, on the routes that have one.
	w = h.do(t, withBody(authed(http.MethodPut, secretPath+"/"+long, testToken), []byte("v")))
	require.Equal(t, http.StatusNotFound, w.Code)

	w = h.do(t, authed(http.MethodDelete, secretPath+"/"+long, testToken))
	require.Equal(t, http.StatusNotFound, w.Code)

	require.Empty(t, v.Held())
}

func TestAnEnvironmentCannotCarryASlash(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)

	w := h.do(t, authed(http.MethodGet, "/secrets/"+testProject+"/a/b", testToken))
	require.Equal(t, http.StatusMethodNotAllowed, w.Code)

	// And a fourth segment matches nothing at all.
	w = h.do(t, withBody(authed(http.MethodPut, "/secrets/"+testProject+"/prod/a/b", testToken), []byte("v")))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Empty(t, v.Held())
}

func TestAVaultFailureIsAnUpstreamFailure(t *testing.T) {
	h := newHarness(t, Config{})
	v := h.vaulted(t)
	v.Fail(connect.NewError(connect.CodeUnavailable, errors.New("the swarm is unreachable")))

	w := h.do(t, withBody(authed(http.MethodPut, secretPath+"/TOKEN", testToken), []byte("v")))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.NotContains(t, bodyOf(t, w), "swarm", "the upstream's own words do not cross")
}
