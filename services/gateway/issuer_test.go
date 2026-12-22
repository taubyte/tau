package gateway

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/certificate"
	cmmock "github.com/taubyte/tau/services/cm/mock"
)

// issuing is a gateway in a cloud whose cm issues certificates.
func issuing(t *testing.T, cfg Config) *harness {
	t.Helper()
	return newHarnessWith(t, compiled(t), cfg, setup{issuing: true})
}

// wildcardOf is the certificate a generated name is issued under: its deployment's
// domain's wildcard.
func wildcardOf(name string) string {
	_, domain, _ := strings.Cut(name, ".")
	return "*." + domain
}

func TestAGeneratedNameTheWildcardDoesNotHoldIsIssued(t *testing.T) {
	name := generatedName(t)
	served := wildcardOf(name)
	cert, key, _ := issued(t, served)
	h := issuing(t, Config{CloudFqdn: "tau.example.io"})
	h.CM.Issue(served, cmmock.Issued{Chain: []byte(cert), Key: []byte(key)})

	got, err := h.Gateway.Certificate(hello(name))
	require.NoError(t, err)
	require.Equal(t, cert, leafOf(t, got))
	require.Equal(t, []string{served}, h.CM.Asked(), "cm is asked for the deployment's wildcard")

	// A name outside the cloud's zone is never asked for under it: cm is asked for it
	// under its project's own zone, which issued nothing here.
	_, err = h.Gateway.Certificate(hello("shop.example.com"))
	require.ErrorIs(t, err, ErrNoCertificate)
	require.Equal(t, []string{served, "shop.example.com"}, h.CM.Asked())

	// An issuance that fails is the handshake's failure.
	h.CM.Refuse(served, "ca down")
	require.Eventually(t, func() bool {
		_, err := h.Gateway.Certificate(hello(name))
		return err != nil
	}, 10*time.Second, 10*time.Millisecond)
	_, err = h.Gateway.Certificate(hello(name))
	require.ErrorContains(t, err, "ca down")
}

func TestTheWildcardWinsOverTheIssuerWhereItCovers(t *testing.T) {
	name := generatedName(t)
	cert, key, _ := issued(t, name)
	h := issuing(t, Config{CloudFqdn: "tau.example.io", Wildcard: certificate.Pair{Certificate: cert, Key: key}})
	got, err := h.Gateway.Certificate(hello(name))
	require.NoError(t, err)
	require.Equal(t, cert, leafOf(t, got))
	require.Empty(t, h.CM.Asked())
}

func TestTheCAsChallengeIsAnsweredBeforeAnyName(t *testing.T) {
	h := issuing(t, Config{CloudFqdn: "tau.example.io"})
	h.CM.Fail(errors.New("cm is out"))
	w := h.do(t, http.MethodGet, "http://nobody.example.com/.well-known/acme-challenge/tok", "")
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "a cm that cannot be asked has no answer yet")

	h.CM.Fail(nil)
	h.CM.Thumbprint("thumb")
	w = h.do(t, http.MethodGet, "http://nobody.example.com/.well-known/acme-challenge/tok", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "tok.thumb", w.Body.String())

	// Without an issuer the path is an ordinary one.
	plain := newHarness(t, Config{CloudFqdn: "tau.example.io"})
	w = plain.do(t, http.MethodGet, "http://nobody.example.com/.well-known/acme-challenge/tok", "")
	require.NotEqual(t, "tok.thumb", w.Body.String())
}

func TestACustomNameIsIssuedForItsProjectAndZone(t *testing.T) {
	cert, key, _ := issued(t, "shop.example.com")
	h := issuing(t, Config{CloudFqdn: "tau.example.io"})
	h.CM.Issue("shop.example.com", cmmock.Issued{Chain: []byte(cert), Key: []byte(key), Project: "shop", Zone: "example.com"})

	got, err := h.Gateway.Certificate(hello("shop.example.com"))
	require.NoError(t, err)
	require.Equal(t, cert, leafOf(t, got))
	require.Equal(t, []string{"shop.example.com"}, h.CM.Asked(), "asked for its project and zone, which cm issues to it")

	h.CM.Refuse("shop.example.com", "not proven")
	require.Eventually(t, func() bool {
		_, err := h.Gateway.Certificate(hello("shop.example.com"))
		return err != nil
	}, 10*time.Second, 10*time.Millisecond)
	_, err = h.Gateway.Certificate(hello("shop.example.com"))
	require.ErrorIs(t, err, ErrNoCertificate)
	require.ErrorContains(t, err, "not proven")

	// A generated name still goes the zone's way.
	name := generatedName(t)
	cert, key, _ = issued(t, wildcardOf(name))
	h.CM.Issue(wildcardOf(name), cmmock.Issued{Chain: []byte(cert), Key: []byte(key)})
	_, err = h.Gateway.Certificate(hello(name))
	require.NoError(t, err)
}
