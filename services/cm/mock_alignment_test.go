package cm

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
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

// claimedBy is what a service claiming a name for a project is told, through the
// client it claims with: where the record goes and its type, that a token is given,
// and that a claim for something that is no project's id is refused.
func claimedBy(t *testing.T, d *Domains, project, fqdn string) []string {
	t.Helper()
	c, err := d.Claim(t.Context(), project, fqdn)
	require.NoError(t, err)
	_, refused := d.Claim(t.Context(), "proj-1", fqdn)
	return []string{c.GetEntry(), c.GetType(), fmt.Sprint(c.GetToken() != ""), fmt.Sprint(errors.Is(refused, ErrBadClaim))}
}

// The mock signs a domain claim as cm does, at the entry cm names it under.
func TestTheMockClaimsAsCmDoes(t *testing.T) {
	const project, fqdn = "01a1e69d-9222-7cb7-aec1-eadfffd7ac13", "Shop.Example.COM."
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	real, err := NewDomains(s.host, at{peers: []peer.ID{s.host.ID()}})
	require.NoError(t, err)
	t.Cleanup(func() { real.Close() })
	want := claimedBy(t, real, project, fqdn)

	m := mock.New(settings.Defaults())
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	require.Eventually(t, func() bool { return len(reader.Find(Protocol).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
	mocked, err := NewDomains(reader.Host(), On(servicetest.As(reader, "reader")))
	require.NoError(t, err)
	t.Cleanup(func() { mocked.Close() })
	require.Equal(t, want, claimedBy(t, mocked, project, fqdn))
	require.Equal(t, []string{project + " shop.example.com", "proj-1 shop.example.com"}, m.Claims())

	m.Fail(errors.New("cm is down"))
	_, err = mocked.Claim(t.Context(), project, fqdn)
	require.Error(t, err)
}

// The mock allocates as cm does: the same name for the same portion, and a name
// another project holds refused as cm refuses it.
func TestTheMockAllocatesAsCmDoes(t *testing.T) {
	f := newFleet(t, 1, false)
	real := f.allocator(t)

	m := mock.New(settings.Defaults())
	m.Zone(zone)
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	require.Eventually(t, func() bool { return len(reader.Find(Protocol).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
	mocked, err := NewAllocator(reader.Host(), On(servicetest.As(reader, "reader")))
	require.NoError(t, err)
	t.Cleanup(func() { mocked.Close() })

	api := []string{schema.GeneratedHost("api", projectID)}
	want, err := real.Allocate(t.Context(), projectID, api)
	require.NoError(t, err)
	got, err := mocked.Allocate(t.Context(), projectID, api)
	require.NoError(t, err)
	require.Equal(t, want, got)

	held := schema.GeneratedHost("held", projectID)
	f.asked(t, held+"."+zone, otherID, 1)
	m.Hold(held+"."+zone, otherID)
	_, err = real.Allocate(t.Context(), projectID, []string{held})
	require.ErrorIs(t, err, ErrTaken)
	_, err = mocked.Allocate(t.Context(), projectID, []string{held})
	require.ErrorIs(t, err, ErrTaken)

	before, after := schema.GeneratedHost("before", projectID), schema.GeneratedHost("after", projectID)
	batch := []string{before, held, after}
	require.Equal(t, refusedAs(t, real, projectID, batch), refusedAs(t, mocked, projectID, batch))
	for _, name := range []string{before, after} {
		holder, _, err := f.nodes[0].holder(t.Context(), name+"."+zone, projectID)
		require.NoError(t, err)
		require.Equal(t, holder, m.Held(name+"."+zone), "the names of a refused ask are held alike: %s", name)
	}

	for asker, names := range map[string][]string{
		"not a project": api,
		otherID:         api,
		projectID:       {"a/b." + schema.GeneratedHost("", projectID)},
	} {
		require.Equal(t, refusedAs(t, real, asker, names), refusedAs(t, mocked, asker, names), asker)
	}
}

// refusedAs is which of cm's refusals an allocation came back with.
func refusedAs(t *testing.T, a *Allocator, project string, names []string) error {
	t.Helper()
	_, err := a.Allocate(t.Context(), project, names)
	for _, sentinel := range []error{ErrTaken, ErrNotGenerated} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	require.NoError(t, err)
	return nil
}
