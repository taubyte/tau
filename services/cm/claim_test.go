package cm

import (
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func domainKeyPair(t *testing.T) domainKey {
	t.Helper()
	raw, err := NewDomainKey()
	require.NoError(t, err)
	k, _, err := domainKind{}.Parse(raw)
	require.NoError(t, err)
	return k
}

// A CLAIM IS FOR ONE PROJECT AND ONE NAME, signed with the cloud's key, and only that
// key's public half reads it.
func TestAClaimIsSignedForOneProjectAndOneName(t *testing.T) {
	k := domainKeyPair(t)
	token, err := signClaim(k.private, projectID, customZone)
	require.NoError(t, err)

	at, err := claimed(token, k.public)
	require.NoError(t, err)
	require.Equal(t, claimAddress(projectID, customZone), at)
	require.NotEqual(t, claimAddress(otherID, customZone), at, "another project's claim on the name is another address")
	require.NotEqual(t, claimAddress(projectID, "other.test"), at, "and so is the project's on another name")

	_, err = claimed(token, domainKeyPair(t).public)
	require.ErrorIs(t, err, errNotSigned, "another cloud's key did not sign it")
	_, err = claimed("not a token", k.public)
	require.ErrorIs(t, err, errNotSigned)
	_, err = claimed(token, []byte("not a key"))
	require.Error(t, err)
	_, err = signClaim([]byte("not a key"), projectID, customZone)
	require.Error(t, err)

	// One signed with another method is no claim, however it reads.
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, claimBody{Address: at}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	require.NoError(t, err)
	_, err = claimed(unsigned, k.public)
	require.ErrorIs(t, err, errNotSigned)
}

// TWO PROJECTS CLAIMING ONE NAME PUBLISH APART, under labels of their own.
func TestTwoProjectsClaimOneNameUnderLabelsOfTheirOwn(t *testing.T) {
	require.NotEqual(t, claimEntry(projectID, customZone), claimEntry(otherID, customZone))
	require.Equal(t, claimEntry(projectID, customZone), claimEntry(projectID, customZone))
}

func TestAClaimNamesAProjectAuthIssued(t *testing.T) {
	for _, bad := range []string{"", "shop", "QmNTj7BY3YNySGaUrfuWjkomCME8fTcynvgHiNdX1hyLME", "00000000-0000-0000-0000-000000000000"} {
		_, err := asProject(bad)
		require.Error(t, err, bad)
	}
	id, err := asProject("0190F3A4-7C1E-7D2A-9B3C-4D5E6F708192")
	require.NoError(t, err)
	require.Equal(t, projectID, id, "spelled one way whatever it was given")
}
