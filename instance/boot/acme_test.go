package boot

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	"github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/certificate/acme/acmetest"
	"github.com/taubyte/tau/pkg/genesis"
	cm "github.com/taubyte/tau/services/cm/client"
	dnsService "github.com/taubyte/tau/services/dns"
	keyring "github.com/taubyte/tau/services/keyring/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// Real issuance from pebble, Let's Encrypt's test CA, in process: it resolves through
// the node's dns (which answers DNS-01), fetches HTTP-01 from the node's clear
// listener, and the node presents the certificates to a client trusting only pebble.

// portOf is the port of a node's listening address.
func portOf(t *testing.T, address string) int {
	t.Helper()
	_, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	n, err := strconv.Atoi(port)
	require.NoError(t, err)
	return n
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
func issuing(t *testing.T, ca *acmetest.CA, cloud, root string, cfg cm.CertificateConfig) File {
	t.Helper()
	minted, err := identity("")
	require.NoError(t, err)
	key, err := keyring.GenerateGenesis()
	require.NoError(t, err)
	require.NoError(t, genesis.File{Key: key}.Write(filepath.Join(root, genesis.Name)))
	cfg.ACME = ca.ACME()
	cfg.ACME.Email = "ops@example.io"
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
	ca := acmetest.Start(t, acmetest.Config{})
	f := issuing(t, ca, cloud, t.TempDir(), cm.CertificateConfig{Challenge: cm.ChallengeHTTP})
	handed := dream.Shipped{}.Hand()
	running, err := Start(t.Context(), f, handed)
	require.NoError(t, err)
	ca.Validate(portOf(t, running.Address()), dnsOf(t, handed.DNS))

	_, err = handed.Manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
	})
	require.NoError(t, err)

	// THE CLOUD CONVERGES BEFORE IT ISSUES: the CA proves the name over HTTP-01 at the
	// address this node's dns gives it, which it gives once the gateway's report has
	// reached placement.
	resolves(t, dnsOf(t, handed.DNS), name)
	res := handshake(t, running.SecureAddress(), name, ca.Roots(t))
	require.Equal(t, []string{name}, res.TLS.PeerCertificates[0].DNSNames)
	require.NotEqual(t, http.StatusNotFound, res.StatusCode, "the gateway found its route for the name over TLS")
	serial := res.TLS.PeerCertificates[0].SerialNumber

	// A NAME OUTSIDE THE ZONE is never issued, and fails its handshake.
	_, err = tls.Dial("tcp", running.SecureAddress(), &tls.Config{RootCAs: ca.Roots(t), ServerName: "shop.example.com"})
	require.Error(t, err)

	// A RESTART ISSUES NOTHING: the CA is gone and the certificate cm kept, its
	// key sealed among cm's secrets, answers.
	require.NoError(t, running.Close())
	ca.Close()
	again, err := Start(t.Context(), f, dream.Shipped{}.Hand())
	require.NoError(t, err)
	defer again.Close()
	res = handshake(t, again.SecureAddress(), name, ca.Roots(t))
	require.Equal(t, serial, res.TLS.PeerCertificates[0].SerialNumber, "the same certificate, from the node's root")
}

func TestTheZoneIsProvedByDNS01AndItsWildcardAnswersEveryService(t *testing.T) {
	const cloud = "tau.example.io"
	compiled, hosts, name := fixtureWithHosts(t, cloud)
	ca := acmetest.Start(t, acmetest.Config{})
	handed := dream.Shipped{}.Hand()
	running, err := Start(t.Context(), issuing(t, ca, cloud, t.TempDir(), cm.CertificateConfig{Wildcard: true}), handed)
	require.NoError(t, err)
	defer running.Close()
	// NO HTTP-01 PORT: pebble is pointed at a port nothing serves, so only
	// DNS-01 can prove anything here.
	ca.Validate(1, dnsOf(t, handed.DNS))

	_, err = handed.Manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
	})
	require.NoError(t, err)

	// A GENERATED NAME, two labels under the zone where the zone's wildcard reaches
	// none, is answered by its deployment's.
	res := handshake(t, running.SecureAddress(), name, ca.Roots(t))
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
		res := handshake(t, l.Addr().String(), service, ca.Roots(t))
		require.Equal(t, []string{"*." + cloud}, res.TLS.PeerCertificates[0].DNSNames, service)
	}
}
