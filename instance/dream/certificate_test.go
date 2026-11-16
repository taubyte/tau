//go:build dreaming

package dream_test

import (
	"bytes"
	"crypto/tls"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/letsencrypt/pebble/v2/ca"
	"github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/services/cm"
)

// TWO CM NODES ASKED AT ONCE MAY BOTH ORDER: cm runs no consensus, so the fleet
// resolves on read, every node ending on the newest issuance, a node handed an older
// one told of it.
func TestEveryNodeEndsOnOneIssuanceOfAServiceName(t *testing.T) {
	// THE CLOUD'S SERVICES ZONE IS CM'S ZONE, so a public service's name is proved by
	// DNS-01 through the fleet's dns.
	const cloud = "dream.test"
	t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	t.Setenv("PEBBLE_WFE_NONCEREJECT", "0")
	t.Setenv("PEBBLE_AUTHZREUSE", "0")

	logger := log.New(io.Discard, "", 0)
	store := db.NewMemoryStore()
	authority := ca.New(logger, store, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "default"}})
	// THE VALIDATION AUTHORITY IS BUILT ONCE THE FLEET IS UP, because it must
	// be told the fleet's dns; until then the directory answers 503.
	var handler atomic.Pointer[http.Handler]
	directory := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := handler.Load()
		if h == nil {
			http.Error(w, "not yet", http.StatusServiceUnavailable)
			return
		}
		(*h).ServeHTTP(w, r)
	}))
	t.Cleanup(directory.Close)

	cfg := cm.Config{Certificate: cm.CertificateConfig{ACME: certificate.ACME{
		Enabled:   true,
		Directory: directory.URL + "/dir",
		RootCA:    string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: directory.Certificate().Raw})),
	}}}
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies: 3,
		Configure: func(index int, c *instance.Config) {
			c.Cloud, c.CloudFqdn = cloud, service.Zone(cloud)
			c.SetSection(service.CM, cfg)
			switch index {
			case 0, 1:
				// PLM ON EVERY NODE, since a public service answers its own name: every
				// node asks for the one name.
				c.Services = append(nodeDream.Running(nodeDream.Shipped{}), service.CM, service.PLM)
			default:
				c.Services = []string{service.Stats, service.PLM}
			}
		},
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	nodes := make([]*nodeDream.Node, 0, 3)
	for _, pid := range u.Pids() {
		nodes = append(nodes, nodeOf(t, u, pid))
	}
	var resolver string
	for _, n := range nodes {
		for _, a := range n.DNSAddrs() {
			if tcp, ok := a.(*net.TCPAddr); ok && resolver == "" {
				resolver = tcp.String()
			}
		}
	}
	require.NotEmpty(t, resolver, "a dns node serves tcp")
	v := va.New(logger, 1, 0, false, resolver, store)
	front := wfe.New(logger, store, v, authority, nil, false, false, 0, 0)
	h := front.Handler()
	handler.Store(&h)

	// plm's own name, under the cloud's services zone, which plm answers itself.
	name := service.PLM + "." + service.Zone(cloud)
	for _, n := range nodes {
		secure := n.TLSConfig()
		require.NotNil(t, secure)
		var cert *tls.Certificate
		require.Eventually(t, func() bool {
			var err error
			cert, err = secure.GetCertificate(&tls.ClientHelloInfo{ServerName: name})
			if err != nil {
				t.Logf("not yet: %v", err)
			}
			return err == nil
		}, 3*time.Minute, time.Second, "every node is answered, from the frontend that runs no cm to the cm nodes")
		require.Equal(t, []string{name}, cert.Leaf.DNSNames)
	}
	require.Eventually(t, func() bool {
		var first []byte
		for _, n := range nodes {
			cert, err := n.TLSConfig().GetCertificate(&tls.ClientHelloInfo{ServerName: name})
			if err != nil {
				return false
			}
			if first != nil && !bytes.Equal(first, cert.Certificate[0]) {
				return false
			}
			first = cert.Certificate[0]
		}
		return true
	}, time.Minute, time.Second, "every node ends on one issuance")
}
