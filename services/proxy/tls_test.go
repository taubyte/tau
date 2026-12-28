package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	cmmock "github.com/taubyte/tau/services/cm/mock"
)

// A real handshake: a test on configuration alone would pass for a proxy answering in
// the clear.

// selfSigned is one PEM blob holding a chain and its key.
func selfSigned(t *testing.T, host string) (blob string, pool *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: host},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{host},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoError(t, err)

	marshalled, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: marshalled})

	pool = x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(certPEM))

	// THE KEY FIRST, deliberately: the blob is split on the block type and not
	// on order, because half of them are written this way.
	return string(keyPEM) + string(certPEM), pool
}

// terminating is a proxy that answers the handshake itself.
func terminating(t *testing.T, res *declared, cfg Config) (*proxied, *workers) {
	t.Helper()

	w := &workers{said: "pong:"}
	s, _ := newCloud(t, res, w).proxy(t, cfg)
	return s, w
}

// spoke is what a handshake and one round trip answered.
type spoke struct {
	body string
	err  error
}

// speaks is a handshake and one round trip through p until one is carried intact,
// and what it answered. A faulted one that completed answered what an intact one
// does, or less.
func (p *proxied) speaks(t *testing.T, sock Socket, pool *x509.CertPool, serverName, want string) (string, error) {
	t.Helper()
	got := intact(t, p, func() spoke {
		body, err := speaks(t, sock, pool, serverName)
		return spoke{body: body, err: err}
	}, func(got spoke) {
		if got.err == nil {
			prefixOf(t, want)(got.body)
		}
	})
	return got.body, got.err
}

// speaks does a handshake and one round trip, and answers with what came back.
func speaks(t *testing.T, sock Socket, pool *x509.CertPool, serverName string) (string, error) {
	t.Helper()

	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second},
		"tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(sock.Port))), &tls.Config{
			RootCAs:    pool,
			ServerName: serverName,
		})
	if err != nil {
		return "", err
	}
	defer c.Close()

	c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		return "", err
	}
	if err := c.CloseWrite(); err != nil {
		return "", err
	}

	body, err := io.ReadAll(c)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return string(body), nil
}

const terminate = "tls:\n    mode: terminate\n    default: given\n"

func terminated(res *declared) { res.tls = terminate }

// terminatedProxy is res terminating TLS.
func terminatedProxy(res *declared) *declared {
	terminated(res)
	return res
}

func TestAGeneratedNameTerminatesWithTheCertificateCmServesItWith(t *testing.T) {
	res := servable()
	terminated(res)
	name := generatedName(t, res)

	c := newCloud(t, res, &workers{said: "pong:"})
	pool := c.certifying(t, name)
	s, _ := c.proxy(t, Config{CloudFqdn: "tau.example.io"})

	sock := socketOf(t, s, pgwire())

	got, err := s.speaks(t, sock, pool, name, "pong:ping")
	require.NoError(t, err, "the deployment's wildcard, verified against the name")
	require.Equal(t, "pong:ping", got)
	// An ask the network failed is asked again.
	if s.faults() == 0 {
		require.Equal(t, []string{wildcardOf(name)}, c.cm.Asked(), "cm is asked for what it serves the name with")
	}
	for _, asked := range c.cm.Asked() {
		require.Equal(t, wildcardOf(name), asked, "cm is asked for what it serves the name with")
	}
}

// A cloud that orders no certificate has none for the name it generated: that
// handshake fails, and the proxy still binds, for the names it can answer.
func TestAGeneratedNameNoCertificateAnswersFailsItsHandshakeOnly(t *testing.T) {
	res := servable()
	terminated(res)
	name := generatedName(t, res)

	s, said := served(t, Config{CloudFqdn: "tau.example.io"}, res, &workers{said: "pong:"})
	sock := socketOf(t, s, pgwire())
	require.NotZero(t, sock.Port)

	_, err := speaks(t, sock, nil, name)
	require.Error(t, err)
	require.Eventually(t, func() bool { return said.told("answers no handshake for \"" + name + "\"") }, 5*time.Second, 10*time.Millisecond, said.all())
}

// held is what cm holds for one of the project's certificates, and the pool a
// client trusts it through.
func held(t *testing.T, provided bool, name string) (cmmock.Issued, *x509.CertPool) {
	t.Helper()
	blob, pool := selfSigned(t, name)
	cert, key := split(t, blob)
	return cmmock.Issued{Chain: []byte(cert), Key: []byte(key), Provided: provided}, pool
}

// leafServed is the leaf a handshake naming no server is answered with.
func leafServed(t *testing.T, sock Socket) (*x509.Certificate, error) {
	t.Helper()
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp",
		net.JoinHostPort("127.0.0.1", strconv.Itoa(int(sock.Port))), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.ConnectionState().PeerCertificates[0], nil
}

func TestAnInjectedNameIsServedWithTheProjectsCertificateNeverTheGeneratedNames(t *testing.T) {
	res := injected(servable(), "db")
	terminated(res)
	name := generatedName(t, res)

	c := newCloud(t, res, &workers{said: "pong:"})
	pool := c.certifying(t, name)
	s, _ := c.proxy(t, Config{CloudFqdn: "tau.example.io"})

	sock := socketOf(t, s, pgwire())
	require.Equal(t, "db.shop.example.com", sock.Host)

	_, err := speaks(t, sock, pool, "db.shop.example.com")
	require.Error(t, err, "the injected name is the project's certificate's, which cm holds nothing for yet")
	_, err = leafServed(t, sock)
	require.Error(t, err, "nor its default, uploaded")

	ordered, orderedPool := held(t, false, "db.shop.example.com")
	c.cm.Hold(projectID, acmeID, ordered)
	require.Eventually(t, func() bool {
		got, err := speaks(t, sock, orderedPool, "db.shop.example.com")
		return err == nil && got == "pong:ping"
	}, 10*time.Second, 20*time.Millisecond, "the certificate covering it, once cm holds it")

	given, _ := held(t, true, "db.shop.example.com")
	c.cm.Hold(projectID, givenID, given)
	require.Eventually(t, func() bool {
		leaf, err := leafServed(t, sock)
		return err == nil && string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})) == string(given.Chain)
	}, 10*time.Second, 20*time.Millisecond, "a client naming no server is answered with the uploaded default")

	got, err := s.speaks(t, sock, pool, name, "pong:ping")
	require.NoError(t, err, "while the name the cloud gave it is still answered with what cm serves it with")
	require.Equal(t, "pong:ping", got)
}

func TestAHandshakeIsAnsweredByTheCertificateCoveringItsName(t *testing.T) {
	generated := generatedName(t, terminatedProxy(injected(servable(), "db")))
	s := &Service{cfg: Config{CloudFqdn: "tau.example.io"}, warn: func(string, ...any) {}}

	type testCase struct {
		name, server, says string
		foreign            bool
	}
	for _, c := range []testCase{
		{"a name one cm orders covers", "db.shop.example.com", "certificate " + acmeID + " is held by cm, and this node reaches no cm to ask", false},
		{"a name none covers", "db.example.org", "no certificate of the project covers db.example.org", false},
		{"no name, with an uploaded default", "", "certificate " + givenID + " is held by cm, and this node reaches no cm to ask", false},
		{"no name, with a default the project does not hold", "", "is not one this project holds", true},
		{"the name the cloud gave it", generated, generated + " is the cloud's name for it, and this node reaches no cm to ask", false},
		{"another name in the cloud's zone, which cm is never asked to order", "other." + generated, "the name the cloud gave this proxy is \"" + generated + "\"", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := injected(servable(), "db")
			res.tls = terminate
			if c.foreign {
				res.uncompilable = append(res.uncompilable, defaultOf(proxyID))
			}
			compiled := compiledBytes(t, res)
			proj, err := specs.Load(compiled)
			if c.foreign {
				// a default naming what is no certificate never loads, so no proxy meets it
				require.ErrorIs(t, err, specs.ErrIncoherent)
				require.ErrorContains(t, err, "tls/default")
				return
			}
			require.NoError(t, err)
			r, id, err := proj.Resource(nil, specs.KindProxy, "pgwire")
			require.NoError(t, err)

			cfg := s.certificateFor(projectID, proj, hostsOf(t, compiled), r, id)
			require.NotNil(t, cfg)
			_, err = cfg.GetCertificate(&tls.ClientHelloInfo{ServerName: c.server})
			require.ErrorIs(t, err, ErrUnservable)
			require.ErrorContains(t, err, c.says)
		})
	}
}

func TestAProxyThatTerminatesNothingNeedsNoCertificate(t *testing.T) {
	s, _ := terminating(t, servable(), Config{CloudFqdn: "tau.example.io"})

	sock := socketOf(t, s, pgwire())
	require.NotZero(t, sock.Port)

	// The deadline is the assertion: a plaintext proxy forwards the ClientHello and the
	// handshake never completes.
	_, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second},
		"tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(sock.Port))), &tls.Config{InsecureSkipVerify: true})
	require.Error(t, err, "there is no handshake to have")
}

// split pulls the two halves back out of one blob, for the tests that need
// them separately.
func split(t *testing.T, blob string) (cert, key string) {
	t.Helper()

	rest := []byte(blob)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			cert += string(pem.EncodeToMemory(block))
			continue
		}
		key += string(pem.EncodeToMemory(block))
	}
	require.NotEmpty(t, cert)
	require.NotEmpty(t, key)
	return cert, key
}
