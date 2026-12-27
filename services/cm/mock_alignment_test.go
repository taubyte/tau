package cm

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/cm/mock"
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

// told is what a client is told: the certificate for name, the HTTP-01 answer for
// a challenge held open, and what it is told of one that is not.
type told struct {
	leaf      []byte
	challenge string
	closed    error
}

func tell(t *testing.T, c *cmclient.Certificates, name string) told {
	t.Helper()
	got, err := c.Certificate(t.Context(), name)
	require.NoError(t, err)
	answer, err := c.Challenge(t.Context(), name, "tok")
	require.NoError(t, err)
	_, closed := c.Challenge(t.Context(), name, "other")
	return told{leaf: got.Leaf.Raw, challenge: answer, closed: closed}
}

// The mock tells a client what cm does: the certificate a name was issued, the
// answer to a challenge held open for the CA, and that none is open for another
// token.
func TestTheMockIssuesAsCmDoes(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	real, err := cmclient.New(f.cms[0]).Certificates(f.cfg)
	require.NoError(t, err)
	t.Cleanup(func() { real.Close() })
	const name = "m." + zone
	cert, err := real.Certificate(t.Context(), name)
	require.NoError(t, err)
	require.NoError(t, s.challenges.PresentHTTP(t.Context(), name, "tok", "tok.thumb"))
	want := tell(t, real, name)
	require.ErrorIs(t, want.closed, cmclient.ErrNoAnswer)

	m := mock.New(cmclient.Defaults())
	m.Issue(name, issuedOf(t, cert))
	m.OpenChallenge(name, "tok", "tok.thumb")
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked, err := cmclient.New(reader).Certificates(f.cfg)
	require.NoError(t, err)
	t.Cleanup(func() { mocked.Close() })

	require.Equal(t, want, tell(t, mocked, name))
}

// claimedBy is what a service claiming a name for a project is told, through the
// client it claims with: where the record goes and its type, that a token is given,
// and that a claim for something that is no project's id is refused.
func claimedBy(t *testing.T, d *cmclient.Domains, project, fqdn string) []string {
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
	real := cmclient.New(f.cms[0]).Domains()
	t.Cleanup(func() { real.Close() })
	want := claimedBy(t, real, project, fqdn)

	m := mock.New(cmclient.Defaults())
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked := cmclient.New(reader).Domains()
	t.Cleanup(func() { mocked.Close() })
	require.Equal(t, want, claimedBy(t, mocked, project, fqdn))
	require.Equal(t, []string{project + " shop.example.com", "proj-1 shop.example.com"}, m.Claims())

	m.Fail(errors.New("cm is down"))
	_, err := mocked.Claim(t.Context(), project, fqdn)
	require.Error(t, err)
}

// assignsAsCm checks g assigns as cm does: nothing before the first ask, then one
// label under zone, kept; what is no deployment refused.
func assignsAsCm(t *testing.T, g *cmclient.Generated, zone string) {
	t.Helper()
	ctx := t.Context()
	prod := &cmv1.DeploymentRef{Project: projectID, Environment: "prod"}
	_, err := g.Get(ctx, prod)
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	first, err := g.Assign(ctx, prod)
	require.NoError(t, err)
	require.Regexp(t, aLabel, first.GetLabel())
	require.Equal(t, first.GetLabel()+"."+zone, first.GetFqdn())
	again, err := g.Get(ctx, prod)
	require.NoError(t, err)
	require.Equal(t, first.GetFqdn(), again.GetFqdn())
	_, err = g.Assign(ctx, &cmv1.DeploymentRef{Project: "proj-1", Environment: "prod"})
	require.ErrorIs(t, err, cmclient.ErrBadDeployment)
}

// The mock assigns a deployment's generated domain as cm does.
func TestTheMockAssignsAsCmDoes(t *testing.T) {
	f := newFleet(t, 1, false)
	real := cmclient.New(f.cms[0]).Generated()
	t.Cleanup(func() { real.Close() })
	assignsAsCm(t, real, zone)

	m := mock.New(cmclient.Defaults()).InZone(zone)
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked := cmclient.New(reader).Generated()
	t.Cleanup(func() { mocked.Close() })
	assignsAsCm(t, mocked, zone)
}

// keptAsCm checks k reads the certificate cm serves a deployment's name with, the
// wildcard of the domain it sits in, and nothing for a name cm keeps none for.
func keptAsCm(t *testing.T, k *cmclient.Kept) {
	t.Helper()
	got, err := k.Certificate(t.Context(), "Web.shop."+zone+".")
	require.NoError(t, err)
	require.Equal(t, "*.shop."+zone, got.GetName())
	block, _ := pem.Decode(got.GetChain())
	require.NotNil(t, block, "a PEM chain")
	require.Positive(t, got.GetNotAfter())
	_, err = k.Certificate(t.Context(), "never.example.com")
	require.ErrorIs(t, err, cmclient.ErrNotKept)
}

// The mock reads back what it keeps as cm does.
func TestTheMockReadsKeptCertificatesAsCmDoes(t *testing.T) {
	f := newFleet(t, 1, true)
	served, err := f.client(t).Certificate(t.Context(), "api.shop."+zone)
	require.NoError(t, err)
	real := cmclient.New(f.cms[0]).Kept()
	t.Cleanup(func() { real.Close() })
	keptAsCm(t, real)

	m := mock.New(cmclient.Defaults())
	m.Issue("*.shop."+zone, issuedOf(t, served))
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked := cmclient.New(reader).Kept()
	t.Cleanup(func() { mocked.Close() })
	keptAsCm(t, mocked)
}

// srvAsCm checks s gives SRV ids as cm does: nothing before the first ask, then one
// id, kept, apart for each deployment; what is no resource refused.
func srvAsCm(t *testing.T, s *cmclient.Srv) {
	t.Helper()
	ctx := t.Context()
	prod := &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: projectID, Environment: "prod"}, Resource: proxyID}
	_, err := s.Get(ctx, prod)
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	first, err := s.Assign(ctx, prod)
	require.NoError(t, err)
	require.Regexp(t, aLabel, first.GetId())
	again, err := s.Get(ctx, prod)
	require.NoError(t, err)
	require.Equal(t, first.GetId(), again.GetId())
	staging, err := s.Assign(ctx, &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: projectID, Environment: "staging"}, Resource: proxyID})
	require.NoError(t, err)
	require.NotEqual(t, first.GetId(), staging.GetId())
	_, err = s.Assign(ctx, &cmv1.ResourceRef{Deployment: prod.GetDeployment(), Resource: "pgwire"})
	require.ErrorIs(t, err, cmclient.ErrBadDeployment)
}

// The mock gives a proxy its SRV id as cm does.
func TestTheMockGivesSrvIDsAsCmDoes(t *testing.T) {
	f := newFleet(t, 1, false)
	real := cmclient.New(f.cms[0]).Srv()
	t.Cleanup(func() { real.Close() })
	srvAsCm(t, real)

	m := mock.New(cmclient.Defaults())
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked := cmclient.New(reader).Srv()
	t.Cleanup(func() { mocked.Close() })
	srvAsCm(t, mocked)
}

// uploadsAsCm checks a project's certificate is uploaded and served as cm does: one
// whose key is not the leaf's refused, one that fits kept, read back without its key,
// and served for names it covers, never for a name it does not.
func uploadsAsCm(t *testing.T, k *cmclient.Kept, c *cmclient.Certificates) {
	t.Helper()
	ctx := t.Context()
	ref := &cmv1.CertificateRef{Project: projectID, Id: certificateID}
	www := "www." + customZone
	chain, key := leafOf(t, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), www)
	_, otherKey := leafOf(t, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), www)

	_, err := k.Upload(ctx, ref, chain, otherKey, []string{www})
	require.ErrorIs(t, err, cmclient.ErrUnfit)
	_, err = k.Held(ctx, ref, true)
	require.ErrorIs(t, err, cmclient.ErrNotKept)

	got, err := k.Upload(ctx, ref, chain, key, []string{www})
	require.NoError(t, err)
	require.Equal(t, []string{www}, got.GetNames())
	read, err := k.Held(ctx, ref, true)
	require.NoError(t, err)
	require.Equal(t, chain, read.GetChain())
	require.True(t, read.GetProvided())

	served, err := c.ForCertificate(ctx, uploaded(projectID, www))
	require.NoError(t, err)
	require.Equal(t, chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: served.Certificate[0]}))
	_, err = c.ForCertificate(ctx, uploaded(projectID, www, "api."+customZone))
	require.Error(t, err, "an upload is served only while it covers every name declared")
}

func TestTheMockTakesUploadsAsCmDoes(t *testing.T) {
	f := newFleet(t, 1, false)
	real := cmclient.New(f.node(t)).Kept()
	t.Cleanup(func() { real.Close() })
	uploadsAsCm(t, real, f.client(t))

	m := mock.New(cmclient.Defaults())
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked := cmclient.New(reader).Kept()
	t.Cleanup(func() { mocked.Close() })
	certs, err := cmclient.New(reader).Certificates(f.cfg)
	require.NoError(t, err)
	t.Cleanup(func() { certs.Close() })
	uploadsAsCm(t, mocked, certs)
}
