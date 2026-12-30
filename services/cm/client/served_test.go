package client_test

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/cm/cmtest"
	"github.com/taubyte/tau/services/keyring/keyringtest"
)

const (
	certificateID = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f7081aa"
	cloudZone     = "tau.example.io"
	customZone    = "shop.test"
)

// cloud is one cm, on a node of its own, ordering nothing, and a node running no cm
// that finds it by discovery; the public DNS cm looks a claim's proof up in.
type cloud struct {
	mn   *peer.Mocknet
	cm   *servicetest.Instance
	node *servicetest.Instance
	dns  *cmtest.Zone
}

func served(t *testing.T) cloud {
	t.Helper()
	mn := peertest.Net(t)
	ring := servicetest.New(t, mn)
	keyringtest.Serve(t, ring).Ringed(t)
	dns := cmtest.ServeZone(t)
	at := servicetest.New(t, mn, ring)
	cmtest.Serve(t, at, client.HostConfig{CloudFqdn: cloudZone, CM: client.Config{Resolver: dns.Addr}})
	n := servicetest.Reaching(servicetest.New(t, mn, at))
	servicetest.Finds(t, n, client.Protocol, at.ID())
	return cloud{mn: mn, cm: at, node: n, dns: dns}
}

// leafOf is a self-signed chain naming names, valid from notBefore to notAfter, and
// its key, both PEM.
func leafOf(t *testing.T, notBefore, notAfter time.Time, names ...string) (chain, key []byte) {
	t.Helper()
	signer, keyPEM, err := acme.MintKey()
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: serial, DNSNames: names, NotBefore: notBefore, NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, signer.Public(), signer)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM
}

func chainOf(c tls.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]})
}

// Until cm's database elects a leader, cm refuses a write as Unavailable, which its
// callers send again, as they send again a call the network failed.
func TestADeploymentKeepsTheGeneratedDomainItWasFirstGiven(t *testing.T) {
	c := served(t)
	g := client.New(c.node).Generated()
	t.Cleanup(func() { g.Close() })
	d := &cmv1.DeploymentRef{Project: project, Environment: "prod"}
	get := func(d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
		return rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Get(t.Context(), d) })
	}
	assign := func(d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
		return rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Assign(t.Context(), d) })
	}

	_, err := get(d)
	require.ErrorIs(t, err, client.ErrNotAssigned)
	given, err := assign(d)
	require.NoError(t, err)
	require.NotEmpty(t, given.GetLabel())
	require.True(t, strings.HasPrefix(given.GetFqdn(), given.GetLabel()+"."), "its fqdn is its label under the cloud's generated zone")
	again, err := assign(d)
	require.NoError(t, err)
	require.Equal(t, given.GetLabel(), again.GetLabel(), "asked again, it is given the same")
	read, err := get(d)
	require.NoError(t, err)
	require.Equal(t, given.GetFqdn(), read.GetFqdn())

	_, err = assign(&cmv1.DeploymentRef{Project: "not a project", Environment: "prod"})
	require.ErrorIs(t, err, client.ErrBadDeployment)
}

func TestAProxyKeepsTheSrvIDItWasFirstGiven(t *testing.T) {
	c := served(t)
	s := client.New(c.node).Srv()
	t.Cleanup(func() { s.Close() })
	r := &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: project, Environment: "prod"}, Resource: certificateID}
	get := func(r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
		return rpctest.Again(t, func() (*cmv1.SrvName, error) { return s.Get(t.Context(), r) })
	}
	assign := func(r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
		return rpctest.Again(t, func() (*cmv1.SrvName, error) { return s.Assign(t.Context(), r) })
	}

	_, err := get(r)
	require.ErrorIs(t, err, client.ErrNotAssigned)
	given, err := assign(r)
	require.NoError(t, err)
	require.Equal(t, given.GetId()+".srv."+service.Zone("servicetest"), given.GetFqdn(), "an SRV id is named under the cloud's services zone")
	read, err := get(r)
	require.NoError(t, err)
	require.Equal(t, given.GetId(), read.GetId())

	_, err = assign(&cmv1.ResourceRef{Deployment: r.Deployment, Resource: "not a resource"})
	require.ErrorIs(t, err, client.ErrBadDeployment)
}

func TestADomainIsProvenOnceItsClaimIsPublished(t *testing.T) {
	c := served(t)
	d := client.New(c.node).Domains()
	t.Cleanup(func() { d.Close() })
	www := "www." + customZone
	claim := func(project, fqdn string) (*cmv1.DomainClaim, error) {
		return rpctest.Again(t, func() (*cmv1.DomainClaim, error) { return d.Claim(t.Context(), project, fqdn) })
	}
	prove := func(project, fqdn string) error {
		return rpctest.Sent(t, func() error { return d.Prove(t.Context(), project, fqdn) })
	}

	claimed, err := claim(project, www)
	require.NoError(t, err)
	require.Equal(t, "txt", claimed.GetType())
	require.ErrorIs(t, prove(project, www), client.ErrUnproven, "nothing is published yet")

	c.dns.Set(claimed.GetEntry(), claimed.GetToken())
	require.NoError(t, prove(project, www))
	require.ErrorIs(t, prove("0190f3a4-7c1e-7d2a-9b3c-4d5e6f708193", www), client.ErrUnproven, "another project's claim is its own")

	_, err = claim("", www)
	require.ErrorIs(t, err, client.ErrBadClaim)
	err = prove("not a project", www)
	require.ErrorIs(t, err, client.ErrUnproven)
	require.ErrorContains(t, err, `project "not a project"`)
}

func TestANodeThatFindsNoCMIsToldSo(t *testing.T) {
	c := client.New(servicetest.New(t, peertest.Net(t)))
	d := &cmv1.DeploymentRef{Project: project, Environment: "prod"}

	_, err := c.Generated().Assign(t.Context(), d)
	require.ErrorIs(t, err, client.ErrNoPeers)
	_, err = c.Srv().Get(t.Context(), &cmv1.ResourceRef{Deployment: d, Resource: certificateID})
	require.ErrorIs(t, err, client.ErrNoPeers)
	_, err = c.Kept().Held(t.Context(), &cmv1.CertificateRef{Project: project, Id: certificateID}, true)
	require.ErrorIs(t, err, client.ErrNoPeers)
	_, err = c.Domains().Claim(t.Context(), project, "www."+customZone)
	require.ErrorIs(t, err, client.ErrNoPeers)
	err = c.Domains().Prove(t.Context(), project, "www."+customZone)
	require.ErrorIs(t, err, client.ErrUnproven)
	require.ErrorIs(t, err, client.ErrNoPeers)

	certs, err := c.Certificates(client.Config{Certificate: client.CertificateConfig{ACME: pkgcertificate.ACME{Enabled: true}, Zone: cloudZone}})
	require.NoError(t, err)
	t.Cleanup(func() { certs.Close() })
	_, err = certs.Challenge(t.Context(), "www."+customZone, "token")
	require.ErrorIs(t, err, client.ErrNoPeers)
	_, err = certs.ForCertificate(t.Context(), client.Declared{Project: project, ID: certificateID, Provided: true, Names: []client.DeclaredName{{Name: "www." + customZone}}})
	require.ErrorIs(t, err, client.ErrNoPeers)
}

func TestAnUploadedCertificateIsServedUntilANewerOneIs(t *testing.T) {
	c := served(t)
	kept := client.New(c.node).Kept()
	t.Cleanup(func() { kept.Close() })
	ref := &cmv1.CertificateRef{Project: project, Id: certificateID}
	www := "www." + customZone
	now := time.Now()

	held := func(ref *cmv1.CertificateRef) (*cmv1.Issued, error) {
		return rpctest.Again(t, func() (*cmv1.Issued, error) { return kept.Held(t.Context(), ref, true) })
	}
	upload := func(chain, key []byte, names ...string) (*cmv1.Issued, error) {
		return rpctest.Again(t, func() (*cmv1.Issued, error) { return kept.Upload(t.Context(), ref, chain, key, names) })
	}

	_, err := held(ref)
	require.ErrorIs(t, err, client.ErrNotKept)
	chain, key := leafOf(t, now.Add(-time.Hour), now.Add(time.Hour), www)
	_, err = upload(chain, key, "deep."+www)
	require.ErrorIs(t, err, client.ErrUnfit)
	_, err = upload(chain, key, www)
	require.NoError(t, err)
	read, err := held(ref)
	require.NoError(t, err)
	require.Equal(t, chain, read.GetChain())
	_, err = rpctest.Again(t, func() (*cmv1.Issued, error) { return kept.Certificate(t.Context(), "api."+cloudZone) })
	require.ErrorIs(t, err, client.ErrNotKept, "a cloud ordering nothing keeps none of its own names")

	certs, err := client.New(c.node).Issued(client.HostConfig{CloudFqdn: cloudZone}, "servicetest")
	require.NoError(t, err)
	t.Cleanup(func() { certs.Close() })
	require.False(t, certs.Ordering())
	_, err = certs.Challenge(t.Context(), www, "token")
	require.ErrorIs(t, err, client.ErrDisabled, "a cloud ordering nothing answers no CA")

	// A READ ON A LIVE SESSION is cached and held. A session is an instant: only a
	// read the network between the node and cm carried whole says it stayed live.
	declared := client.Declared{Project: project, ID: certificateID, Provided: true, Names: []client.DeclaredName{{Name: www, Zone: customZone}}}
	for {
		require.Eventually(t, func() bool { return certs.Sessions() == 1 }, 10*time.Second, 20*time.Millisecond)
		before := c.mn.Faulted(c.node.ID(), c.cm.ID())
		served, err := certs.ForCertificate(t.Context(), declared)
		cached, holding := certs.Cached(), certs.Held()
		if c.mn.Faulted(c.node.ID(), c.cm.ID()) == before {
			require.NoError(t, err)
			require.Equal(t, chain, chainOf(served))
			require.Equal(t, 1, cached)
			require.Equal(t, []string{www}, holding)
			break
		}
		require.True(t, err == nil || rpc.Reads{}.Again(err), "a read the network faulted answered %v", err)
	}

	newer, newerKey := leafOf(t, now.Add(-time.Hour), now.Add(2*time.Hour), www)
	_, err = upload(newer, newerKey, www)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		got, err := certs.ForCertificate(t.Context(), declared)
		return err == nil && string(chainOf(got)) == string(newer)
	}, 10*time.Second, 20*time.Millisecond, "cm tells a node holding one of a newer one")

	_, err = certs.Certificate(t.Context(), "api."+cloudZone)
	require.ErrorIs(t, err, client.ErrDisabled, "a cloud ordering nothing issues none of its own names")
	_, err = certs.GetCertificate(&tls.ClientHelloInfo{})
	require.ErrorContains(t, err, "names no server")
	_, err = certs.GetCertificate(&tls.ClientHelloInfo{ServerName: "api." + cloudZone})
	require.ErrorIs(t, err, client.ErrDisabled)
	require.NotNil(t, certs.TLSConfig().GetCertificate)
	require.NoError(t, certs.Close())
}

// A client told the cloud orders certificates asks cm for them; a cm that orders none
// refuses, and the refusal is the client's to name.
func TestAClientAskingACMThatOrdersNoneIsToldItIsDisabled(t *testing.T) {
	c := served(t)
	certs, err := client.New(c.node).Certificates(client.Config{Certificate: client.CertificateConfig{
		ACME: pkgcertificate.ACME{Enabled: true},
		Zone: cloudZone,
	}})
	require.NoError(t, err)
	t.Cleanup(func() { certs.Close() })
	require.True(t, certs.Ordering())

	_, err = rpctest.Again(t, func() (string, error) { return certs.Challenge(t.Context(), "api."+cloudZone, "token") })
	require.ErrorIs(t, err, client.ErrDisabled, "a cm ordering none holds no challenge open")
	_, err = certs.Challenge(t.Context(), "api."+cloudZone, "a/b")
	require.ErrorIs(t, err, client.ErrNoAnswer, "no token a CA sends is asked of cm")
	_, err = certs.Challenge(t.Context(), "api/"+cloudZone, "token")
	require.ErrorIs(t, err, client.ErrNoAnswer, "nor a host that is no name")
	_, err = rpctest.Again(t, func() (tls.Certificate, error) { return certs.Certificate(t.Context(), "api."+cloudZone) })
	require.ErrorIs(t, err, client.ErrDisabled)
	_, err = certs.Certificate(t.Context(), "api.elsewhere.test")
	require.ErrorIs(t, err, client.ErrNotZone)
}

func TestAPublicServiceInACloudIssuingNoneServesNoOwnName(t *testing.T) {
	c := served(t)
	named, err := client.New(c.node).Named(client.HostConfig{CloudFqdn: cloudZone}, "servicetest")
	require.NoError(t, err)
	_, err = named.Certificate(&tls.ClientHelloInfo{ServerName: "cm." + service.Zone("servicetest")})
	require.ErrorIs(t, err, client.ErrIssuesNone)
	require.NoError(t, named.Close())

	ordering := client.HostConfig{CloudFqdn: cloudZone, CM: client.Config{Certificate: client.CertificateConfig{ACME: pkgcertificate.ACME{Enabled: true}}}}
	named, err = client.New(c.node).Named(ordering, "servicetest")
	require.NoError(t, err)
	_, err = rpctest.Again(t, func() (*tls.Certificate, error) {
		return named.Certificate(&tls.ClientHelloInfo{ServerName: "cm." + service.Zone("servicetest")})
	})
	require.ErrorIs(t, err, client.ErrDisabled, "its name is asked of cm, which orders none here")
	require.NoError(t, named.Close())

	certs, err := client.New(c.node).Issued(client.HostConfig{}, "servicetest")
	require.NoError(t, err)
	require.Nil(t, certs, "a cloud with no zone serves no certificate")
	_, err = client.New(c.node).Issued(client.HostConfig{CM: client.Config{Certificate: client.CertificateConfig{ACME: pkgcertificate.ACME{Enabled: true}}}}, "servicetest")
	require.ErrorIs(t, err, client.ErrNoZone)
}

func TestACertificatesClientNeedsANodeAndAZone(t *testing.T) {
	_, err := client.New(nil).Certificates(client.Config{})
	require.ErrorIs(t, err, client.ErrNoHost)
	n := servicetest.New(t, peertest.Net(t))
	_, err = client.New(n).Certificates(client.Config{})
	require.ErrorIs(t, err, client.ErrNoZone, "a cloud ordering none still serves uploads under its zone")
	_, err = client.New(n).Certificates(client.Config{Certificate: client.CertificateConfig{ACME: pkgcertificate.ACME{Enabled: true}}})
	require.ErrorIs(t, err, client.ErrNoZone)
}

func TestACertificateConfigIsCheckedAndFilled(t *testing.T) {
	on := pkgcertificate.ACME{Enabled: true}
	got, err := client.CertificateConfig{ACME: on, Zone: "Tau.Example.IO.", Services: "tau.servicetest."}.Normalised()
	require.NoError(t, err)
	require.Equal(t, "tau.example.io", got.Zone)
	require.Equal(t, "tau.servicetest", got.Services)
	require.Equal(t, client.ChallengeDNS, got.Challenge, "dns-01 is the default")

	_, err = client.CertificateConfig{ACME: on, Zone: cloudZone, Challenge: client.ChallengeHTTP}.Normalised()
	require.NoError(t, err)
	_, err = client.CertificateConfig{ACME: on, Zone: cloudZone, Challenge: client.ChallengeHTTP, Wildcard: true}.Normalised()
	require.ErrorContains(t, err, "dns-01 only")
	_, err = client.CertificateConfig{ACME: on, Zone: cloudZone, Challenge: "tls-alpn-01"}.Normalised()
	require.ErrorContains(t, err, "neither")
	_, err = client.CertificateConfig{ACME: on}.Normalised()
	require.ErrorIs(t, err, client.ErrNoZone)
	_, err = client.CertificateConfig{Zone: cloudZone}.Normalised()
	require.ErrorIs(t, err, client.ErrDisabled)
}

func TestARefusalIsNamedByItsSentinel(t *testing.T) {
	for code, want := range map[connect.Code]error{
		connect.CodeInvalidArgument:    client.ErrNotZone,
		connect.CodeFailedPrecondition: client.ErrUnproven,
		connect.CodeUnimplemented:      client.ErrDisabled,
	} {
		require.ErrorIs(t, client.Unwire(connect.NewError(code, errors.New("no"))), want)
	}
	other := connect.NewError(connect.CodeInternal, errors.New("no"))
	require.Equal(t, other, client.Unwire(other), "any other refusal is itself")
	plain := errors.New("no")
	require.Equal(t, plain, client.Unwire(plain))
}
