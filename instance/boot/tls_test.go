package boot

import (
	"context"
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
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/instance"
	"github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/gateway"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// A real handshake against the node's listener: the wildcard answers a generated
// gateway name and reaches the gateway.

func wildcardFor(t *testing.T, name string) (certificate.Pair, *x509.CertPool) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{name},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &private.PublicKey, private)
	require.NoError(t, err)
	marshalled, err := x509.MarshalECPrivateKey(private)
	require.NoError(t, err)

	p := certificate.Pair{
		Certificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		Key:         string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: marshalled})),
	}
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM([]byte(p.Certificate)))
	return p, pool
}

// fixtureWithHosts is the vocabulary's project and the names it answers on
// under the cloud's zone, and the last of its generated gateway names.
func fixtureWithHosts(t *testing.T, cloud string) ([]byte, []string, string) {
	t.Helper()
	c, err := schema.New(schema.WithLocal("../../pkg/tcc/taubyte/v2/fixtures/basic"), schema.WithBranch("main"), schema.WithProject("shop"))
	require.NoError(t, err)
	obj, _, err := c.Compile(context.Background())
	require.NoError(t, err)
	mapped, err := specs.Map(obj)
	require.NoError(t, err)
	compiled, err := specs.Encode(mapped)
	require.NoError(t, err)

	p, err := specs.Load(compiled)
	require.NoError(t, err)
	at := specs.Place{Project: "shop", Environment: "prod", Org: "acme", Cloud: cloud}
	var hosts []string
	var generated string
	for _, h := range p.Hosts() {
		hosts = append(hosts, h.In(at))
		if h.Generated && h.Kind == specs.KindGateway {
			generated = h.In(at)
		}
	}
	require.NotEmpty(t, generated)
	return compiled, hosts, generated
}

func TestTheNodeTerminatesAGeneratedNameWithTheCloudsWildcard(t *testing.T) {
	const cloud = "tau.example.io"
	compiled, hosts, name := fixtureWithHosts(t, cloud)
	wildcard, pool := wildcardFor(t, name)

	f := admit(t, File{
		Node: instance.Config{
			Services:  []string{service.Manifests, service.Gateway},
			CloudFqdn: cloud,
			Sections:  map[string]any{service.Gateway: gateway.Config{Wildcard: wildcard}},
		},
		Root:   t.TempDir(),
		Listen: []string{"/ip4/127.0.0.1/tcp/0"},
		HTTP:   "127.0.0.1:0",
		HTTPS:  "127.0.0.1:0",
	})
	handed := dream.Shipped{}.Hand()
	running, err := Start(t.Context(), f, handed)
	require.NoError(t, err)
	defer running.Close()
	require.NotEmpty(t, running.Address(), "the clear listener is still bound")
	require.NotEmpty(t, running.SecureAddress())

	_, err = handed.Manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
	})
	require.NoError(t, err)

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: name}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+running.SecureAddress()+"/", nil)
	require.NoError(t, err)
	req.Host = name

	res, err := client.Do(req)
	require.NoError(t, err, "the handshake verified the wildcard against the name")
	defer res.Body.Close()
	_, err = io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, name, res.TLS.PeerCertificates[0].DNSNames[0])
	require.NotEqual(t, http.StatusNotFound, res.StatusCode, "the gateway found its route for the name over TLS")

	// A NAME THE WILDCARD DOES NOT COVER fails its handshake rather than being
	// answered with a certificate for something else.
	_, err = tls.Dial("tcp", running.SecureAddress(), &tls.Config{RootCAs: pool, ServerName: "shop.example.com"})
	require.Error(t, err)
}

func TestTheHTTPSAddressIsInTheFile(t *testing.T) {
	out, err := yaml.Marshal(File{HTTPS: ":8443", Open: true})
	require.NoError(t, err)
	back, err := Read(write(t, string(out)))
	require.NoError(t, err)
	require.Equal(t, ":8443", back.HTTPS)
}

func TestAnHTTPSAddressAlreadyTakenIsAnError(t *testing.T) {
	first, err := Start(t.Context(), admit(t, File{
		Node:   instance.Config{Services: []string{service.Manifests, service.Gateway}},
		Root:   t.TempDir(),
		Listen: []string{"/ip4/127.0.0.1/tcp/0"},
		HTTPS:  "127.0.0.1:0",
	}), dream.Shipped{}.Hand())
	require.NoError(t, err)
	defer first.Close()
	require.Empty(t, first.Address(), "no clear listener was asked for")

	_, err = Start(t.Context(), admit(t, File{
		Node:   instance.Config{Services: []string{service.Manifests, service.Gateway}},
		Root:   t.TempDir(),
		Listen: []string{"/ip4/127.0.0.1/tcp/0"},
		HTTPS:  first.SecureAddress(),
	}), dream.Shipped{}.Hand())
	require.ErrorContains(t, err, "listening on")
}

func TestATerminatingNodeTellsItsGatewayAndKeepsItsSection(t *testing.T) {
	var cfg instance.Config
	require.NoError(t, yaml.Unmarshal([]byte("gateway:\n  maxbody: 1024\n"), &cfg))

	told, err := servedOverTLS(cfg)
	require.NoError(t, err)
	var section gateway.Config
	require.NoError(t, told.Section(service.Gateway, &section))
	require.True(t, section.TLS)
	require.Equal(t, int64(1024), section.MaxBody, "what the operator wrote is kept")
	require.Equal(t, map[string]any{"maxbody": 1024}, cfg.Sections[service.Gateway], "and the file's own config is not changed")

	none, err := servedOverTLS(instance.Config{})
	require.NoError(t, err)
	var fresh gateway.Config
	require.NoError(t, none.Section(service.Gateway, &fresh))
	require.True(t, fresh.TLS, "a node whose file names no gateway section gets one")
}
