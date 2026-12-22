package boot

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/letsencrypt/pebble/v2/ca"
	"github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	"github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/genesis"
	cm "github.com/taubyte/tau/services/cm/client"
	dnsService "github.com/taubyte/tau/services/dns"
	keyring "github.com/taubyte/tau/services/keyring/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// Real issuance from pebble, Let's Encrypt's test CA, in process: it resolves through
// the node's dns (which answers DNS-01), fetches HTTP-01 from the node's clear
// listener, and the node presents the certificates to a client trusting only pebble.

// pebble serves an ACME directory over TLS. Its validation authority is built
// once the node is up, because it must be told the node's http port.
type pebble struct {
	server *httptest.Server
	ca     *ca.CAImpl
	db     *db.MemoryStore
	logger *log.Logger
	wfe    atomic.Pointer[http.Handler]
}

func startPebble(t *testing.T) *pebble {
	t.Helper()
	t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	// NO NONCE IS REJECTED: pebble refuses 5% of good nonces by default, and each
	// refusal costs the client an exponential backoff of up to ten seconds, so a
	// run that drew a few spent its whole wait on them. Retrying a bad nonce is the
	// ACME client's job, not what these tests are about.
	t.Setenv("PEBBLE_WFE_NONCEREJECT", "0")
	// EVERY ORDER IS PROVED: pebble otherwise reuses a valid authorization at
	// random, so whether a renewal reaches the challenge would be chance.
	t.Setenv("PEBBLE_AUTHZREUSE", "0")
	p := &pebble{db: db.NewMemoryStore(), logger: log.New(io.Discard, "", 0)}
	p.ca = ca.New(p.logger, p.db, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "default"}})
	p.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := p.wfe.Load()
		if h == nil {
			http.Error(w, "not yet", http.StatusServiceUnavailable)
			return
		}
		(*h).ServeHTTP(w, r)
	}))
	t.Cleanup(p.server.Close)
	return p
}

// validate points the validation authority at the node.
func (p *pebble) validate(t *testing.T, httpAddress, resolver string) {
	t.Helper()
	_, port, err := net.SplitHostPort(httpAddress)
	require.NoError(t, err)
	httpPort, err := strconv.Atoi(port)
	require.NoError(t, err)
	v := va.New(p.logger, httpPort, 0, false, resolver, p.db)
	front := wfe.New(p.logger, p.db, v, p.ca, nil, false, false, 0, 0)
	h := front.Handler()
	p.wfe.Store(&h)
}

func (p *pebble) directoryCA() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.server.Certificate().Raw}))
}

func (p *pebble) roots(t *testing.T) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(p.ca.GetRootCert(0).PEM()))
	return pool
}

// dnsOf is the node's own dns listener over tcp, which is how pebble asks:
// the node answers its generated names itself, as it does for a cloud whose
// zone is delegated to its dns nodes.
func dnsOf(t *testing.T, server *dnsService.Service) string {
	t.Helper()
	for _, a := range server.Addrs() {
		if tcp, ok := a.(*net.TCPAddr); ok {
			return tcp.String()
		}
	}
	t.Fatal("the node serves no dns over tcp")
	return ""
}

// resolves waits until the dns server at address answers name with an address.
func resolves(t *testing.T, address, name string) {
	t.Helper()
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}}
	require.Eventually(t, func() bool {
		addrs, err := r.LookupHost(t.Context(), name)
		return err == nil && len(addrs) > 0
	}, time.Minute, 100*time.Millisecond, "the node's dns never answered %s", name)
}

// handshake is a request to address for name, over a handshake that verifies with
// roots. A first handshake for a name waits on its order only so long: the order
// goes on, the cloud's rather than the handshake's, and a later handshake is
// answered with what it issued.
func handshake(t *testing.T, address, name string, roots *x509.CertPool) *http.Response {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: name}}}
	var res *http.Response
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+address+"/", nil)
		if !assert.NoError(c, err) {
			return
		}
		req.Host = name
		res, err = client.Do(req)
		assert.NoError(c, err, "the handshake verified a certificate pebble issued for the name")
	}, 3*time.Minute, 500*time.Millisecond)
	_, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	res.Body.Close()
	return res
}

// issuing is a single node that runs everything issuance needs: the gateway, the
// dns server, the keyring cm seals its keys under and cm, which orders. Its root
// holds the genesis.yaml a cloud's first boot finds.
func issuing(t *testing.T, ca *pebble, cloud, root string, cfg cm.CertificateConfig) File {
	t.Helper()
	minted, err := identity("")
	require.NoError(t, err)
	key, err := keyring.GenerateGenesis()
	require.NoError(t, err)
	require.NoError(t, genesis.File{Key: key}.Write(filepath.Join(root, genesis.Name)))
	cfg.ACME = certificate.ACME{
		Enabled:   true,
		Directory: ca.server.URL + "/dir",
		Email:     "ops@example.io",
		RootCA:    ca.directoryCA(),
	}
	return admit(t, File{
		Node: instance.Config{
			Services: []string{service.Manifests, service.Placement, service.Gateway, service.DNS, service.Keyring, service.CM, service.Auth},
			// THE CLOUD WHOSE SERVICES ZONE IS THE ZONE: auth answers auth.tau.<cloud>.
			Cloud:     strings.TrimPrefix(cloud, "tau."),
			CloudFqdn: cloud,
			Sections:  map[string]any{service.CM: cm.Config{Certificate: cfg}, service.DNS: dnsService.Config{Listen: "127.0.0.1:0"}},
		},
		Root:       root,
		PrivateKey: base64.StdEncoding.EncodeToString(minted),
		Listen:     []string{"/ip4/127.0.0.1/tcp/0"},
		HTTP:       "127.0.0.1:0",
		HTTPS:      "127.0.0.1:0",
	})
}

func TestAGeneratedNameIsIssuedByACMEAndServedOverTLS(t *testing.T) {
	const cloud = "tau.example.io"
	compiled, hosts, name := fixtureWithHosts(t, cloud)
	ca := startPebble(t)
	f := issuing(t, ca, cloud, t.TempDir(), cm.CertificateConfig{Challenge: cm.ChallengeHTTP})
	handed := dream.Shipped{}.Hand()
	running, err := Start(t.Context(), f, handed)
	require.NoError(t, err)
	ca.validate(t, running.Address(), dnsOf(t, handed.DNS))

	_, err = handed.Manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
	})
	require.NoError(t, err)

	// THE CLOUD CONVERGES BEFORE IT ISSUES: the CA proves the name over HTTP-01 at the
	// address this node's dns gives it, which it gives once the gateway's report has
	// reached placement.
	resolves(t, dnsOf(t, handed.DNS), name)
	res := handshake(t, running.SecureAddress(), name, ca.roots(t))
	require.Equal(t, []string{name}, res.TLS.PeerCertificates[0].DNSNames)
	require.NotEqual(t, http.StatusNotFound, res.StatusCode, "the gateway found its route for the name over TLS")
	serial := res.TLS.PeerCertificates[0].SerialNumber

	// A NAME OUTSIDE THE ZONE is never issued, and fails its handshake.
	_, err = tls.Dial("tcp", running.SecureAddress(), &tls.Config{RootCAs: ca.roots(t), ServerName: "shop.example.com"})
	require.Error(t, err)

	// A RESTART ISSUES NOTHING: the CA is gone and the certificate cm kept, its
	// key sealed among cm's secrets, answers.
	require.NoError(t, running.Close())
	ca.server.Close()
	again, err := Start(t.Context(), f, dream.Shipped{}.Hand())
	require.NoError(t, err)
	defer again.Close()
	res = handshake(t, again.SecureAddress(), name, ca.roots(t))
	require.Equal(t, serial, res.TLS.PeerCertificates[0].SerialNumber, "the same certificate, from the node's root")
}

func TestTheZoneIsProvedByDNS01AndItsWildcardAnswersEveryService(t *testing.T) {
	const cloud = "tau.example.io"
	compiled, hosts, name := fixtureWithHosts(t, cloud)
	ca := startPebble(t)
	handed := dream.Shipped{}.Hand()
	running, err := Start(t.Context(), issuing(t, ca, cloud, t.TempDir(), cm.CertificateConfig{Wildcard: true}), handed)
	require.NoError(t, err)
	defer running.Close()
	// NO HTTP-01 PORT: pebble is pointed at a port nothing serves, so only
	// DNS-01 can prove anything here.
	ca.validate(t, "127.0.0.1:1", dnsOf(t, handed.DNS))

	_, err = handed.Manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
	})
	require.NoError(t, err)

	// A GENERATED NAME, two labels under the zone where the zone's wildcard reaches
	// none, is answered by its deployment's.
	res := handshake(t, running.SecureAddress(), name, ca.roots(t))
	_, domain, _ := strings.Cut(name, ".")
	require.Equal(t, []string{"*." + domain}, res.TLS.PeerCertificates[0].DNSNames)

	// A PUBLIC SERVICE'S NAME is answered by the wildcard, which it holds itself.
	secure := running.TLSConfig()
	require.NotNil(t, secure)
	l, err := tls.Listen("tcp", "127.0.0.1:0", secure)
	require.NoError(t, err)
	defer l.Close()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), ReadHeaderTimeout: time.Minute}
	go server.Serve(l)
	defer server.Close()
	for _, service := range []string{"auth." + cloud} {
		res := handshake(t, l.Addr().String(), service, ca.roots(t))
		require.Equal(t, []string{"*." + cloud}, res.TLS.PeerCertificates[0].DNSNames, service)
	}
}
