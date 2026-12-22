package control

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
)

var shop = &controlv1.ClaimRequest{Project: testProject, Fqdn: "shop.example.com"}

func TestAnAdminGetsTheTXTRecordToSet(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)
	h.links.Grant(testProject, testUser, authclient.Admin)

	got, err := h.domains.Claim(t.Context(), as(testToken, shop))
	require.NoError(t, err)
	require.Regexp(t, `^[0-9a-f]{8}\.shop\.example\.com$`, got.Msg.GetEntry(), "under a label of the project's own")
	require.Equal(t, "txt", got.Msg.GetType())
	require.Equal(t, cmmock.TokenOf(testProject, "shop.example.com"), got.Msg.GetToken())
	require.Equal(t, []string{testProject + " shop.example.com"}, d.Claims())

	d.Fail(errors.New("cm is down"))
	_, err = h.domains.Claim(t.Context(), as(testToken, shop))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	require.NotContains(t, err.Error(), "cm is down")
}

func TestOnlyAnAdminClaimsADomain(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)
	h.links.Grant(testProject, testUser, authclient.Contributor)
	_, err := h.domains.Claim(t.Context(), as(testToken, shop))
	require.Equal(t, connect.CodeNotFound, codeOf(err))
	require.Empty(t, d.Claims())

	_, err = h.domains.Claim(t.Context(), as("", shop))
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))
}

// NO CM ON THE NETWORK is no claim, and out of reach.
func TestCMOutOfReachIsUnavailable(t *testing.T) {
	h := newHarness(t, Config{})
	_, err := h.domains.Claim(t.Context(), as(testToken, shop))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
}
