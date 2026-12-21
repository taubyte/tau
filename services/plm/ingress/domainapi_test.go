package ingress

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	auth "github.com/taubyte/tau/services/auth/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
)

const domainPath = "/domain/shop.example.com/for/" + testProject

func TestTheOwnerGetsTheTXTRecordToSet(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)

	w := h.do(t, authed(http.MethodPost, domainPath, testToken))
	require.Equal(t, http.StatusOK, w.Code)
	var got DomainClaim
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Regexp(t, `^[0-9a-f]{8}\.shop\.example\.com$`, got.Entry, "under a label of the project's own")
	require.Equal(t, "txt", got.Type)
	require.Equal(t, cmmock.TokenOf(testProject, "shop.example.com"), got.Token)
	require.Equal(t, []string{testProject + " shop.example.com"}, d.Claims())

	d.Fail(errors.New("cm is down"))
	w = h.do(t, authed(http.MethodPost, domainPath, testToken))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestOnlyAnAdminMayClaimADomain(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)
	h.links.Grant(testProject, testUser, auth.Contributor)
	w := h.do(t, authed(http.MethodPost, domainPath, testToken))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Empty(t, d.Claims())

	w = h.do(t, authed(http.MethodPost, domainPath, ""))
	require.Equal(t, http.StatusUnauthorized, w.Code)

	// NO CM ON THE NETWORK is no claim, and out of reach.
	none := newHarness(t, Config{})
	w = none.do(t, authed(http.MethodPost, domainPath, testToken))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}
