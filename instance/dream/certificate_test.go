//go:build dreaming

package dream_test

import (
	"bytes"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/certificate/acme/acmetest"
	cm "github.com/taubyte/tau/services/cm/client"
)

// TWO CM NODES ASKED AT ONCE MAY BOTH ORDER: cm runs no consensus, so the fleet
// resolves on read, every node ending on the newest issuance, a node handed an older
// one told of it.
func TestEveryNodeEndsOnOneIssuanceOfAServiceName(t *testing.T) {
	// THE CLOUD'S SERVICES ZONE IS CM'S ZONE, so a public service's name is proved by
	// DNS-01 through the fleet's dns.
	const cloud = "dream.test"
	// THE VALIDATION AUTHORITY IS BUILT ONCE THE FLEET IS UP, because it must be
	// told the fleet's dns.
	authority := acmetest.Start(t, acmetest.Config{})
	cfg := cm.Config{Certificate: cm.CertificateConfig{ACME: authority.ACME()}}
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
				c.Services = []string{service.PLM}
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
	authority.Validate(1, resolver)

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
