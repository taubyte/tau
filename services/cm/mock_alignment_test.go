package cm

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/cm/settings"
)

// issuedOf is a certificate as cm keeps it: its chain and key in PEM.
func issuedOf(t *testing.T, c tls.Certificate) mock.Issued {
	t.Helper()
	var chain []byte
	for _, der := range c.Certificate {
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	key, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	require.NoError(t, err)
	return mock.Issued{Chain: chain, Key: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})}
}

// told is what a client is told: the certificate for name, and the HTTP-01 answer
// for a token.
type told struct {
	leaf      []byte
	challenge string
}

func tell(t *testing.T, c *Client, name string) told {
	t.Helper()
	got, err := c.Certificate(t.Context(), name)
	require.NoError(t, err)
	answer, ok := c.Challenge("tok")
	require.True(t, ok)
	return told{leaf: got.Leaf.Raw, challenge: answer}
}

// The mock tells a client what cm does: the certificate a name was issued, and the
// answer to the CA's challenge.
func TestTheMockIssuesAsCmDoes(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	real, err := NewClient(s.host, at{peers: []peer.ID{s.host.ID()}}, f.cfg)
	require.NoError(t, err)
	t.Cleanup(func() { real.Close() })
	const name = "m." + zone
	cert, err := real.Certificate(t.Context(), name)
	require.NoError(t, err)
	thumbprint, err := s.thumbprint(t.Context())
	require.NoError(t, err)
	want := tell(t, real, name)

	m := mock.New(settings.Defaults())
	m.Issue(name, issuedOf(t, cert))
	m.Thumbprint(thumbprint)
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	require.Eventually(t, func() bool { return len(reader.Find(Protocol).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
	mocked, err := NewClient(reader.Host(), On(servicetest.As(reader, "reader")), f.cfg)
	require.NoError(t, err)
	t.Cleanup(func() { mocked.Close() })

	require.Equal(t, want, tell(t, mocked, name))
}
