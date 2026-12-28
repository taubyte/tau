package gateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// Ends in a real handshake: a test on configuration alone would pass for a
// gateway answering in the clear.

// issued is a certificate for the names given, as the PEM halves and as the
// pool a client trusts it through.
func issued(t *testing.T, names ...string) (cert, key string, pool *x509.CertPool) {
	t.Helper()

	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: names[0]},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              names,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &private.PublicKey, private)
	require.NoError(t, err)
	marshalled, err := x509.MarshalECPrivateKey(private)
	require.NoError(t, err)

	cert = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	key = string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: marshalled}))
	pool = x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM([]byte(cert)))
	return cert, key, pool
}

// generatedName is the name the cloud generates for the fixture's storefront, the
// website's gateway: unguarded, so a handshake on it reaches a page.
func generatedName(t *testing.T) string {
	t.Helper()
	p, err := specs.Load(compiled(t))
	require.NoError(t, err)
	for _, host := range p.Hosts() {
		if host.Generated && host.Kind == gatewayKind && host.Name == "storefront" {
			return host.In(placed("tau.example.io"))
		}
	}
	t.Fatal("the fixture's storefront has no generated name")
	return ""
}

// providing is the fixture with the certificate its shop gateway names provided.
func providing(t *testing.T) []byte {
	t.Helper()
	c := decoded(t, compiled(t))
	require.NotEmpty(t, c.GetObject().GetCertificate())
	for _, cert := range c.GetObject().GetCertificate() {
		cert.Source = specs.CertificateSourceProvided
	}
	return encoded(t, c)
}

func hello(name string) *tls.ClientHelloInfo { return &tls.ClientHelloInfo{ServerName: name} }

// certificate is what the gateway answers a handshake for name with, asked again as
// called says.
func (h *harness) certificate(t testing.TB, name string) (*tls.Certificate, error) {
	t.Helper()
	return called(t, h, func() (*tls.Certificate, error) { return h.Gateway.Certificate(hello(name)) })
}

func leafOf(t *testing.T, c *tls.Certificate) string {
	t.Helper()
	require.NotNil(t, c)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]}))
}

func TestANameNothingHoldsACertificateForFailsItsHandshakeAndNothingElse(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: "tau.example.io"})

	_, err := h.certificate(t, "shop.example.com")
	require.ErrorIs(t, err, ErrNoCertificate)

	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout", "")
	require.Equal(t, http.StatusOK, w.Code, "a default asked for nothing a plain request breaks")

	// A GENERATED NAME in a cloud that orders no certificate has none: only cm
	// certifies a name it generated.
	asked := h.asked()
	_, err = h.certificate(t, generatedName(t)+".")
	require.ErrorIs(t, err, ErrNoCertificate)
	require.ErrorContains(t, err, "orders no certificate")
	require.Equal(t, asked, h.asked(), "cm is asked nothing for it")
}

func TestAHandshakeForNothingIsRefused(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: "tau.example.io"})

	_, err := h.Gateway.Certificate(hello(""))
	require.ErrorIs(t, err, ErrNoServerName)

	_, err = h.certificate(t, "nobody.example.com")
	require.ErrorIs(t, err, ErrNoCertificate)
	require.Equal(t, http.StatusNotFound, statusOf(err), "nothing serves the name")
}

// A provided certificate is served once it is uploaded, on a cloud that orders
// nothing too: only an upload, never an order, answers it.
func TestAProvidedCertificateIsServedOnceUploaded(t *testing.T) {
	h := newHarnessOf(t, providing(t), Config{CloudFqdn: "tau.example.io"})
	_, err := h.certificate(t, "shop.example.com")
	require.ErrorIs(t, err, ErrNoCertificate, "nothing is uploaded yet")

	cert, key, _ := issued(t, "example.com", "*.example.com")
	h.CM.Hold("shop", exampleCertificate, cmmock.Issued{Chain: []byte(cert), Key: []byte(key)})
	_, err = h.certificate(t, "shop.example.com")
	require.ErrorIs(t, err, ErrNoCertificate, "an ordered one does not answer a provided certificate")

	h.CM.Hold("shop", exampleCertificate, cmmock.Issued{Chain: []byte(cert), Key: []byte(key), Provided: true})
	require.Eventually(t, func() bool {
		got, err := h.Gateway.Certificate(hello("shop.example.com"))
		return err == nil && leafOf(t, got) == cert
	}, 10*time.Second, 10*time.Millisecond)
}

func TestANameNoCertificateCoversHasNone(t *testing.T) {
	h := issuing(t, Config{CloudFqdn: "tau.example.io"})
	proj, err := called(t, h, func() (*specs.Project, error) {
		proj, _, err := h.Gateway.projects.At(t.Context(), manifests.Deployment{Project: "shop", Environment: "prod"})
		return proj, err
	})
	require.NoError(t, err)
	_, err = h.Gateway.certificateOf(t.Context(), proj, "shop", "shop.example.org")
	require.ErrorIs(t, err, ErrNoCertificate)
	require.ErrorContains(t, err, "no certificate of the project covers shop.example.org")
	require.Empty(t, h.asked(), "cm is asked nothing for it")
}

// A node that reaches no cm holds no project's certificate.
func TestANodeReachingNoCMHoldsNoProjectsCertificate(t *testing.T) {
	proj, err := specs.Load(compiled(t))
	require.NoError(t, err)
	s := &Service{cfg: Config{CloudFqdn: "tau.example.io"}}
	_, err = s.certificateOf(t.Context(), proj, "shop", "shop.example.com")
	require.ErrorIs(t, err, ErrNoCertificate)
	require.ErrorContains(t, err, "reaches no cm")
}

func TestAProvidedCertificateIsRefusedInTheClearWhereNothingTerminates(t *testing.T) {
	h := newHarnessOf(t, providing(t), Config{})
	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout", "")
	require.Equal(t, http.StatusMisdirectedRequest, w.Code)
	require.Contains(t, w.Body.String(), "provides its own certificate")
	require.Empty(t, h.Workers.seen(), "nothing was invoked for it")

	h = newHarnessOf(t, providing(t), Config{TLS: true})
	w = h.do(t, http.MethodPost, "http://shop.example.com/checkout", "")
	require.Equal(t, http.StatusOK, w.Code)
}

func TestARealHandshakeReachesTheRoute(t *testing.T) {
	name := generatedName(t)
	served := wildcardOf(name)
	cert, key, pool := issued(t, served)
	h := issuing(t, Config{CloudFqdn: "tau.example.io", TLS: true})
	h.CM.Issue(served, cmmock.Issued{Chain: []byte(cert), Key: []byte(key)})
	h.Workers.hosting(t, tarball(t, shopSite))

	srv := httptest.NewUnstartedServer(h.Gateway.Handler())
	srv.TLS = &tls.Config{GetCertificate: h.Gateway.Certificate, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: name}}}
	t.Cleanup(client.CloseIdleConnections)

	// A handshake the gateway could not complete now fails as a 503 does, and is
	// made again as one is sent again.
	got := again(t, h, func() (outcome[*http.Response], int) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/", nil)
		require.NoError(t, err)
		req.Host = name
		res, err := client.Do(req)
		if err != nil {
			return outcome[*http.Response]{err: err}, http.StatusServiceUnavailable
		}
		t.Cleanup(func() { res.Body.Close() })
		return outcome[*http.Response]{v: res}, res.StatusCode
	})
	require.NoError(t, got.err)
	res := got.v
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.Equal(t, "<h1>storefront</h1>", string(body), "the website's files, over TLS")
	require.Equal(t, served, res.TLS.PeerCertificates[0].DNSNames[0], "the deployment's wildcard, which cm serves the name with")
}
