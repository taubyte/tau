package cm

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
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
	got, err := rpctest.Again(t, func() (tls.Certificate, error) { return c.Certificate(t.Context(), name) })
	require.NoError(t, err)
	challenge := func(token string) (string, error) {
		return rpctest.Again(t, func() (string, error) { return c.Challenge(t.Context(), name, token) })
	}
	answer, err := challenge("tok")
	require.NoError(t, err)
	_, closed := challenge("other")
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
	cert, err := rpctest.Again(t, func() (tls.Certificate, error) { return real.Certificate(t.Context(), name) })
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
	reader := servicetest.Reaching(servicetest.New(t, mn, node))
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
	claim := func(project string) (*cmv1.DomainClaim, error) {
		return rpctest.Again(t, func() (*cmv1.DomainClaim, error) { return d.Claim(t.Context(), project, fqdn) })
	}
	c, err := claim(project)
	require.NoError(t, err)
	_, refused := claim("proj-1")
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
	reader := servicetest.Reaching(servicetest.New(t, mn, node))
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked := cmclient.New(reader).Domains()
	t.Cleanup(func() { mocked.Close() })
	sent := []string{project + " shop.example.com", "proj-1 shop.example.com"}
	for {
		from, before := len(m.Claims()), mn.Faulted(reader.ID(), node.ID())
		require.Equal(t, want, claimedBy(t, mocked, project, fqdn))
		heard := m.Claims()[from:]
		if mn.Faulted(reader.ID(), node.ID()) == before {
			require.Equal(t, sent, heard)
			break
		}
		// A claim whose answer the network lost is heard again when it is sent
		// again: each was heard, in the order sent, maybe more than once.
		require.Equal(t, sent, slices.Compact(heard))
	}

	m.Fail(errors.New("cm is down"))
	_, err := mocked.Claim(t.Context(), project, fqdn)
	require.Error(t, err)
}

// assignsAsCm checks g assigns as cm does: nothing before the first ask, then one
// label under zone, kept; what is no deployment refused.
func assignsAsCm(t *testing.T, g *cmclient.Generated, zone string) {
	t.Helper()
	ctx := t.Context()
	get := func(d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
		return rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Get(ctx, d) })
	}
	assign := func(d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
		return rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Assign(ctx, d) })
	}
	prod := &cmv1.DeploymentRef{Project: projectID, Environment: "prod"}
	_, err := get(prod)
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	first, err := assign(prod)
	require.NoError(t, err)
	require.Regexp(t, aLabel, first.GetLabel())
	require.Equal(t, first.GetLabel()+"."+zone, first.GetFqdn())
	again, err := get(prod)
	require.NoError(t, err)
	require.Equal(t, first.GetFqdn(), again.GetFqdn())
	_, err = assign(&cmv1.DeploymentRef{Project: "proj-1", Environment: "prod"})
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
	reader := servicetest.Reaching(servicetest.New(t, mn, node))
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked := cmclient.New(reader).Generated()
	t.Cleanup(func() { mocked.Close() })
	assignsAsCm(t, mocked, zone)
}

// keptAsCm checks k reads the certificate cm serves a deployment's name with, the
// wildcard of the domain it sits in, and nothing for a name cm keeps none for.
func keptAsCm(t *testing.T, k *cmclient.Kept) {
	t.Helper()
	certificate := func(name string) (*cmv1.Issued, error) {
		return rpctest.Again(t, func() (*cmv1.Issued, error) { return k.Certificate(t.Context(), name) })
	}
	got, err := certificate("Web.shop." + zone + ".")
	require.NoError(t, err)
	require.Equal(t, "*.shop."+zone, got.GetName())
	block, _ := pem.Decode(got.GetChain())
	require.NotNil(t, block, "a PEM chain")
	require.Positive(t, got.GetNotAfter())
	_, err = certificate("never.example.com")
	require.ErrorIs(t, err, cmclient.ErrNotKept)
}

// The mock reads back what it keeps as cm does.
func TestTheMockReadsKeptCertificatesAsCmDoes(t *testing.T) {
	f := newFleet(t, 1, true)
	c := f.client(t)
	served, err := rpctest.Again(t, func() (tls.Certificate, error) { return c.Certificate(t.Context(), "api.shop."+zone) })
	require.NoError(t, err)
	real := cmclient.New(f.cms[0]).Kept()
	t.Cleanup(func() { real.Close() })
	keptAsCm(t, real)

	m := mock.New(cmclient.Defaults())
	m.Issue("*.shop."+zone, issuedOf(t, served))
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.Reaching(servicetest.New(t, mn, node))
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
	get := func(r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
		return rpctest.Again(t, func() (*cmv1.SrvName, error) { return s.Get(ctx, r) })
	}
	assign := func(r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
		return rpctest.Again(t, func() (*cmv1.SrvName, error) { return s.Assign(ctx, r) })
	}
	prod := &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: projectID, Environment: "prod"}, Resource: proxyID}
	_, err := get(prod)
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	first, err := assign(prod)
	require.NoError(t, err)
	require.Regexp(t, aLabel, first.GetId())
	again, err := get(prod)
	require.NoError(t, err)
	require.Equal(t, first.GetId(), again.GetId())
	staging, err := assign(&cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: projectID, Environment: "staging"}, Resource: proxyID})
	require.NoError(t, err)
	require.NotEqual(t, first.GetId(), staging.GetId())
	_, err = assign(&cmv1.ResourceRef{Deployment: prod.GetDeployment(), Resource: "pgwire"})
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
	reader := servicetest.Reaching(servicetest.New(t, mn, node))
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
	upload := func(key []byte) (*cmv1.Issued, error) {
		return rpctest.Again(t, func() (*cmv1.Issued, error) { return k.Upload(ctx, ref, chain, key, []string{www}) })
	}
	held := func() (*cmv1.Issued, error) {
		return rpctest.Again(t, func() (*cmv1.Issued, error) { return k.Held(ctx, ref, true) })
	}
	forCertificate := func(names ...string) (tls.Certificate, error) {
		return rpctest.Again(t, func() (tls.Certificate, error) {
			return c.ForCertificate(ctx, uploaded(projectID, certificateID, names...))
		})
	}

	_, err := upload(otherKey)
	require.ErrorIs(t, err, cmclient.ErrUnfit)
	_, err = held()
	require.ErrorIs(t, err, cmclient.ErrNotKept)

	got, err := upload(key)
	require.NoError(t, err)
	require.Equal(t, []string{www}, got.GetNames())
	read, err := held()
	require.NoError(t, err)
	require.Equal(t, chain, read.GetChain())
	require.True(t, read.GetProvided())

	served, err := forCertificate(www)
	require.NoError(t, err)
	require.Equal(t, chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: served.Certificate[0]}))
	_, err = forCertificate(www, "api."+customZone)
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
	reader := servicetest.Reaching(servicetest.New(t, mn, node))
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked := cmclient.New(reader).Kept()
	t.Cleanup(func() { mocked.Close() })
	certs, err := cmclient.New(reader).Certificates(f.cfg)
	require.NoError(t, err)
	t.Cleanup(func() { certs.Close() })
	uploadsAsCm(t, mocked, certs)
}
