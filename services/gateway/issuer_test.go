package gateway

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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

func TestAGeneratedNameIsServedWithTheCertificateCmServesItWith(t *testing.T) {
	name := generatedName(t)
	served := wildcardOf(name)
	cert, key, _ := issued(t, served)
	h := issuing(t, Config{CloudFqdn: "tau.example.io"})
	h.CM.Issue(served, cmmock.Issued{Chain: []byte(cert), Key: []byte(key)})

	got, err := h.Gateway.Certificate(hello(name))
	require.NoError(t, err)
	require.Equal(t, cert, leafOf(t, got))
	require.Equal(t, []string{served}, h.CM.Asked(), "cm is asked for the deployment's wildcard")

	// A name outside the cloud's zone is never asked for under it: cm is asked for
	// the project's certificate covering it, which holds nothing here.
	_, err = h.Gateway.Certificate(hello("shop.example.com"))
	require.ErrorIs(t, err, ErrNoCertificate)
	require.Equal(t, []string{served, "certificate " + exampleCertificate}, h.CM.Asked())

	// An issuance that fails is the handshake's failure.
	h.CM.Refuse(served, "ca down")
	require.Eventually(t, func() bool {
		_, err := h.Gateway.Certificate(hello(name))
		return err != nil
	}, 10*time.Second, 10*time.Millisecond)
	_, err = h.Gateway.Certificate(hello(name))
	require.ErrorContains(t, err, "ca down")
}

// A CA's HTTP-01 request is answered before any name is looked up, and only with
// what cm holds open for its host and token.
func TestTheCAsChallengeIsAnsweredOnlyWhenCmHoldsItOpen(t *testing.T) {
	const challenge = "http://nobody.example.com/.well-known/acme-challenge/tok"
	h := issuing(t, Config{CloudFqdn: "tau.example.io"})
	w := h.do(t, http.MethodGet, challenge, "")
	require.Equal(t, http.StatusNotFound, w.Code, "a token cm holds no challenge open for")

	h.CM.OpenChallenge("nobody.example.com", "tok", "tok.thumb")
	w = h.do(t, http.MethodGet, challenge, "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "tok.thumb", w.Body.String())

	w = h.do(t, http.MethodGet, "http://other.example.com/.well-known/acme-challenge/tok", "")
	require.Equal(t, http.StatusNotFound, w.Code, "the token of another host")
	w = h.do(t, http.MethodGet, "http://nobody.example.com/.well-known/acme-challenge/a%2Fb", "")
	require.Equal(t, http.StatusNotFound, w.Code, "no token a CA sends")

	h.CM.Fail(errors.New("cm is out"))
	w = h.do(t, http.MethodGet, challenge, "")
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "a cm that cannot be asked has not said no")

	h.CM.Fail(nil)
	h.CM.CloseChallenge("nobody.example.com", "tok")
	w = h.do(t, http.MethodGet, challenge, "")
	require.Equal(t, http.StatusNotFound, w.Code, "a challenge the CA decided")

	// On a cloud that orders nothing the path is an ordinary one: a project may
	// answer its own CA there.
	plain := newHarness(t, Config{CloudFqdn: "tau.example.io"})
	plain.CM.OpenChallenge("nobody.example.com", "tok", "tok.thumb")
	w = plain.do(t, http.MethodGet, challenge, "")
	require.NotEqual(t, "tok.thumb", w.Body.String())
	require.NotEqual(t, http.StatusServiceUnavailable, w.Code, "it is routed as any path is, not held for an answer")
}

// exampleCertificate is the fixture's certificate, declaring every name in its zone.
const exampleCertificate = "acf7165f-ade1-4fc1-b70e-917c900b3cb8"

func TestAProjectsNameIsServedWithTheCertificateCoveringIt(t *testing.T) {
	h := issuing(t, Config{CloudFqdn: "tau.example.io"})
	_, err := h.Gateway.Certificate(hello("shop.example.com"))
	require.ErrorIs(t, err, ErrNoCertificate, "cm holds nothing for it yet")
	require.Equal(t, []string{"certificate " + exampleCertificate}, h.CM.Asked(), "cm is asked for the certificate covering the name, not for the name")

	cert, key, _ := issued(t, "example.com", "*.example.com")
	h.CM.Hold("shop", exampleCertificate, cmmock.Issued{Chain: []byte(cert), Key: []byte(key)})
	require.Eventually(t, func() bool {
		got, err := h.Gateway.Certificate(hello("Shop.Example.com."))
		return err == nil && leafOf(t, got) == cert
	}, 10*time.Second, 10*time.Millisecond)

	// ONE THAT NO LONGER COVERS every name its certificate declares fails the
	// handshake, saying which.
	narrow, narrowKey, _ := issued(t, "shop.example.com")
	h.CM.Hold("shop", exampleCertificate, cmmock.Issued{Chain: []byte(narrow), Key: []byte(narrowKey)})
	require.Eventually(t, func() bool {
		_, err := h.Gateway.Certificate(hello("shop.example.com"))
		return err != nil
	}, 10*time.Second, 10*time.Millisecond)
	_, err = h.Gateway.Certificate(hello("shop.example.com"))
	require.ErrorIs(t, err, ErrNoCertificate)
	require.ErrorContains(t, err, "does not cover")

	// A generated name still goes the zone's way.
	name := generatedName(t)
	cert, key, _ = issued(t, wildcardOf(name))
	h.CM.Issue(wildcardOf(name), cmmock.Issued{Chain: []byte(cert), Key: []byte(key)})
	_, err = h.Gateway.Certificate(hello(name))
	require.NoError(t, err)
}
