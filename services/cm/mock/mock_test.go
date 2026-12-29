package mock_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	"github.com/taubyte/tau/services/cm"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/cm/mock"
)

type node struct {
	peer.Node
	*service.Served
}

func (n node) Peer() peer.Node          { return n.Node }
func (node) Running() []service.Running { return nil }
func (node) Config(any) error           { return nil }
func (node) Root() string               { return "" }
func (node) Cloud() string              { return "mock-test" }
func (node) Region() string             { return "" }
func (node) Now() time.Time             { return time.Now() }

func TestTheMockAnswersWhatItWasToldAndChangesWhenTold(t *testing.T) {
	cm := mock.New(cmclient.Defaults())
	got, err := cm.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, cmclient.Defaults(), got)

	changed := cmclient.Defaults()
	changed.Replication = 5
	cm.Set(changed)
	got, err = cm.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, 5, got.Replication)

	cm.Fail(errors.New("gone"))
	_, err = cm.Settings(t.Context())
	require.ErrorContains(t, err, "gone")
	cm.Fail(nil)
	_, err = cm.Settings(t.Context())
	require.NoError(t, err)
}

func TestTheMockListensOnCmsProtocolUntilClosed(t *testing.T) {
	mn := peertest.Net(t)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	n := node{Node: p, Served: &service.Served{}}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	cm := mock.New(cmclient.Defaults()).On(n)
	require.Equal(t, mock.Descriptor, cm.Descriptor())
	require.NoError(t, cm.Close(), "closing one never started")
	require.NoError(t, cm.Start(t.Context()))
	require.Contains(t, p.Host().Mux().Protocols(), cmclient.Protocol)
	served, ok := n.Local(cmclient.Protocol)
	require.True(t, ok, "the node it started on does not serve cm's protocol with it")
	require.Same(t, cm, served)
	require.NoError(t, cm.Close())
}

// read is the region's settings as a reader on mn finds them through the settings
// client, with node the one serving them.
func read(t *testing.T, mn *peer.Mocknet, node *servicetest.Instance) cmclient.Region {
	t.Helper()
	reader := servicetest.New(t, mn, node)
	c := cmclient.New(reader).Settings()
	t.Cleanup(func() { c.Close() })
	var got cmclient.Region
	require.Eventually(t, func() bool {
		var err error
		got, err = c.Settings(t.Context())
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "the settings were never read")
	return got
}

// A mock answering the defaults is read as a cm is: a test reading through it reads
// what a fresh cm would answer.
func TestTheMockAnswersAsCmDoes(t *testing.T) {
	mn := peertest.Net(t)
	real := servicetest.New(t, mn)
	c, err := cm.New(real.For(t, cm.Name))
	require.NoError(t, err)
	real.Start(t, cm.Name, c)

	apart := peertest.Net(t)
	mocked := servicetest.New(t, apart)
	mocked.Start(t, service.CM, mock.New(cmclient.Defaults()).On(mocked.For(t, service.CM)))

	require.Equal(t, read(t, mn, real), read(t, apart, mocked))
}

// selfSigned is a certificate for name, as cm keeps one: chain and key in PEM.
func selfSigned(t *testing.T, name string) mock.Issued {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	k, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return mock.Issued{
		Chain: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		Key:   pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k}),
	}
}

// What the mock issues: a name in the cloud's zone, one in a project's own, a name it
// refuses, and nothing while it fails.
func TestTheMockIssuesWhatItWasToldAndRefusesWhatItWasNot(t *testing.T) {
	m := mock.New(cmclient.Defaults())
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	servicetest.Finds(t, reader, cm.Protocol, node.ID())
	c, err := cmclient.New(reader).Certificates(cmclient.Config{Certificate: cmclient.CertificateConfig{Zone: "tau.example.io", ACME: certificate.ACME{Enabled: true}}})
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })

	first := selfSigned(t, "a.tau.example.io")
	m.Issue("A.tau.example.io.", first)
	got, err := c.Certificate(t.Context(), "a.tau.example.io")
	require.NoError(t, err)
	require.Equal(t, "a.tau.example.io", got.Leaf.Subject.CommonName)

	second := selfSigned(t, "a.tau.example.io")
	m.Issue("a.tau.example.io", second)
	require.Eventually(t, func() bool {
		got, err := c.Certificate(t.Context(), "a.tau.example.io")
		return err == nil && string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: got.Leaf.Raw})) == string(second.Chain)
	}, 10*time.Second, 10*time.Millisecond, "a reader holding the first is told of the second")

	const project, id = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192", "0190f3a4-7c1e-7d2a-9b3c-4d5e6f7081aa"
	declared := func(project string, provided bool, names ...string) cmclient.Declared {
		d := cmclient.Declared{Project: project, ID: id, Provided: provided}
		for _, n := range names {
			d.Names = append(d.Names, cmclient.DeclaredName{Name: n, Zone: "example.com"})
		}
		return d
	}
	m.Hold(project, id, selfSigned(t, "shop.example.com"))
	_, err = c.ForCertificate(t.Context(), declared(project, false, "shop.example.com"))
	require.NoError(t, err)
	_, err = c.ForCertificate(t.Context(), declared(project, true, "shop.example.com"))
	require.Error(t, err, "an ordered certificate is not served as an upload")
	_, err = c.ForCertificate(t.Context(), declared(project, false, "shop.example.com", "api.example.com"))
	require.ErrorContains(t, err, "does not cover api.example.com")
	_, err = c.ForCertificate(t.Context(), declared("other", false, "shop.example.com"))
	require.Error(t, err, "another project's certificate is not this one's")
	require.Contains(t, m.Asked(), "certificate "+id)

	require.Contains(t, m.Asked(), "a.tau.example.io")

	// A READ BOUND TO A SESSION IS MADE TWICE, to see nothing changed while it was
	// bound, and is still one ask: the reader above holds a session by now.
	m.Issue("bound.tau.example.io", selfSigned(t, "bound.tau.example.io"))
	_, err = c.Certificate(t.Context(), "bound.tau.example.io")
	require.NoError(t, err)
	asks := 0
	for _, name := range m.Asked() {
		if name == "bound.tau.example.io" {
			asks++
		}
	}
	require.Equal(t, 1, asks, "one Obtain is one ask")

	m.Refuse("b.tau.example.io", "the CA is down")
	_, err = c.Certificate(t.Context(), "b.tau.example.io")
	require.ErrorContains(t, err, "the CA is down")
	_, err = c.Certificate(t.Context(), "never.tau.example.io")
	require.Error(t, err)

	_, err = c.Challenge(t.Context(), "a.tau.example.io", "tok")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer)
	m.OpenChallenge("A.Tau.Example.IO.", "tok", "tok.thumb")
	answer, err := c.Challenge(t.Context(), "a.tau.example.io", "tok")
	require.NoError(t, err)
	require.Equal(t, "tok.thumb", answer)
	_, err = c.Challenge(t.Context(), "b.tau.example.io", "tok")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer, "another host")
	m.CloseChallenge("a.tau.example.io", "tok")
	_, err = c.Challenge(t.Context(), "a.tau.example.io", "tok")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer, "a challenge decided")

	conn, err := rpc.NewClient(reader.Host(), node.ID(), cm.Protocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	api := cmv1connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	ref := &cmv1.CertificateRef{Project: project, Id: id}
	held, err := api.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Certificate: ref}))
	require.NoError(t, err)
	require.Equal(t, id, held.Msg.GetCertificate().GetId())
	require.Equal(t, []string{"shop.example.com"}, held.Msg.GetNames())
	require.Positive(t, held.Msg.GetNotAfter())
	_, err = api.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Certificate: ref, Provided: true}))
	require.Error(t, err, "it was ordered, not uploaded")

	// AN UPLOAD is checked as cm checks one, and held as provided.
	upload := selfSigned(t, "up.example.com")
	_, err = api.Upload(t.Context(), connect.NewRequest(&cmv1.UploadRequest{Certificate: ref, Chain: upload.Chain, Key: selfSigned(t, "up.example.com").Key, Names: []string{"up.example.com"}}))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "a key that is not the leaf's")
	_, err = api.Upload(t.Context(), connect.NewRequest(&cmv1.UploadRequest{Certificate: &cmv1.CertificateRef{Id: id}, Chain: upload.Chain, Key: upload.Key}))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "no project")
	up, err := api.Upload(t.Context(), connect.NewRequest(&cmv1.UploadRequest{Certificate: ref, Chain: upload.Chain, Key: upload.Key, Names: []string{"up.example.com"}}))
	require.NoError(t, err)
	require.True(t, up.Msg.GetProvided())
	_, err = c.ForCertificate(t.Context(), declared(project, true, "up.example.com"))
	require.NoError(t, err)
	_, err = api.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Name: "never.example.com"}))
	require.Error(t, err)

	m.Issue("bad.tau.example.io", mock.Issued{Chain: []byte("not pem")})
	held, err = api.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Name: "bad.tau.example.io"}))
	require.NoError(t, err)
	require.Zero(t, held.Msg.GetNotAfter(), "a chain that does not parse expires never")
	bad := selfSigned(t, "worse.tau.example.io")
	m.Issue("worse.tau.example.io", mock.Issued{Chain: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")}), Key: bad.Key})
	held, err = api.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Name: "worse.tau.example.io"}))
	require.NoError(t, err)
	require.Zero(t, held.Msg.GetNotAfter())

	m.Fail(errors.New("gone"))
	_, err = c.Certificate(t.Context(), "c.tau.example.io")
	require.ErrorContains(t, err, "gone")
	_, err = api.Challenge(t.Context(), connect.NewRequest(&cmv1.ChallengeRequest{Host: "a.tau.example.io", Token: "tok"}))
	require.ErrorContains(t, err, "gone")
	_, err = c.Challenge(t.Context(), "a.tau.example.io", "tok")
	require.ErrorContains(t, err, "gone")
	require.NotErrorIs(t, err, cmclient.ErrNoAnswer, "a cm that cannot say is not a no")
}

// The mock signs a claim for a project's name at the entry cm names it under,
// refuses one for no project, and fails as a test says.
func TestTheMockClaimsWhatItIsAskedAndRefusesTheRest(t *testing.T) {
	const project = "01a1e69d-9222-7cb7-aec1-eadfffd7ac13"
	m := mock.New(cmclient.Defaults())
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	in.Start(t, service.CM, m.On(in.For(t, service.CM)))
	reader := servicetest.New(t, mn, in)
	servicetest.Finds(t, reader, cmclient.Protocol, in.ID())
	d := cmclient.New(reader).Domains()
	t.Cleanup(func() { d.Close() })

	c, err := d.Claim(t.Context(), project, "Shop.Example.COM.")
	require.NoError(t, err)
	require.Regexp(t, `^[0-9a-f]{8}\.shop\.example\.com$`, c.GetEntry())
	require.Equal(t, "txt", c.GetType())
	require.Equal(t, mock.TokenOf(project, "shop.example.com"), c.GetToken())

	_, err = d.Claim(t.Context(), "not a project", "shop.example.com")
	require.ErrorIs(t, err, cmclient.ErrBadClaim)
	_, err = d.Claim(t.Context(), project, "")
	require.ErrorIs(t, err, cmclient.ErrBadClaim)
	m.Fail(errors.New("gone"))
	_, err = d.Claim(t.Context(), project, "shop.example.com")
	require.Error(t, err)
	// A claim answered Unavailable is asked again within the reader's retry, so how
	// many times the failing one was asked is the retry's, not the mock's.
	claims := m.Claims()
	require.Greater(t, len(claims), 3, "the failing claim was never asked")
	require.Equal(t, []string{project + " shop.example.com", "not a project shop.example.com", project + " "}, claims[:3])
	for _, asked := range claims[3:] {
		require.Equal(t, project+" shop.example.com", asked)
	}
}

// The mock gives each deployment the label LabelOf says, under the zone it is told,
// keeps it, refuses what is no deployment and fails as a test says.
func TestTheMockAssignsEachDeploymentItsLabel(t *testing.T) {
	const project = "01a1e69d-9222-7cb7-aec1-eadfffd7ac13"
	m := mock.New(cmclient.Defaults()).InZone("G.Example.IO.")
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	in.Start(t, service.CM, m.On(in.For(t, service.CM)))
	reader := servicetest.New(t, mn, in)
	servicetest.Finds(t, reader, cmclient.Protocol, in.ID())
	g := cmclient.New(reader).Generated()
	t.Cleanup(func() { g.Close() })
	ctx := t.Context()
	prod := &cmv1.DeploymentRef{Project: project, Environment: "prod"}
	canary := &cmv1.DeploymentRef{Project: project, Environment: "prod", Shadow: "canary"}

	_, err := g.Get(ctx, prod)
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	for range 2 {
		d, err := g.Assign(ctx, prod)
		require.NoError(t, err)
		label := mock.LabelOf(project, "prod", "")
		require.Equal(t, label, d.GetLabel())
		require.Equal(t, label+".g.example.io", d.GetFqdn())
	}
	d, err := g.Assign(ctx, canary)
	require.NoError(t, err)
	require.Equal(t, mock.LabelOf(project, "prod", "canary"), d.GetLabel())
	read, err := g.Get(ctx, canary)
	require.NoError(t, err)
	require.Equal(t, d.GetFqdn(), read.GetFqdn())
	require.Equal(t, []string{project + "/prod", project + "/prod/canary"}, m.Assigned())

	_, err = g.Assign(ctx, &cmv1.DeploymentRef{Project: "not a project", Environment: "prod"})
	require.ErrorIs(t, err, cmclient.ErrBadDeployment)
	_, err = g.Get(ctx, &cmv1.DeploymentRef{Project: project})
	require.ErrorIs(t, err, cmclient.ErrBadDeployment)
	m.Fail(errors.New("gone"))
	_, err = g.Get(ctx, prod)
	require.Error(t, err)
	require.NotErrorIs(t, err, cmclient.ErrNotAssigned)

	unzoned := mock.New(cmclient.Defaults())
	apart := servicetest.New(t, mn)
	apart.Start(t, service.CM, unzoned.On(apart.For(t, service.CM)))
	far := servicetest.New(t, mn, apart)
	servicetest.Finds(t, far, cmclient.Protocol, apart.ID())
	bare := cmclient.New(far).Generated()
	t.Cleanup(func() { bare.Close() })
	d, err = bare.Assign(ctx, prod)
	require.NoError(t, err)
	require.Empty(t, d.GetFqdn(), "a mock told no zone named one")
}

// The mock gives each proxy the SRV id SrvOf says, named under the services zone it is
// told, keeps it, refuses what is no resource and fails as a test says.
func TestTheMockGivesEachProxyItsSrvID(t *testing.T) {
	const (
		project = "01a1e69d-9222-7cb7-aec1-eadfffd7ac13"
		proxy   = "93045188-aa64-809f-839d-cfa4d8aa77bb"
	)
	m := mock.New(cmclient.Defaults()).UnderServices("Tau.Example.IO.")
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	in.Start(t, service.CM, m.On(in.For(t, service.CM)))
	reader := servicetest.New(t, mn, in)
	servicetest.Finds(t, reader, cmclient.Protocol, in.ID())
	s := cmclient.New(reader).Srv()
	t.Cleanup(func() { s.Close() })
	ctx := t.Context()
	ref := &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: project, Environment: "prod"}, Resource: proxy}

	_, err := s.Get(ctx, ref)
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	want := m.AssignSrv(project, "prod", "", proxy)
	require.Equal(t, mock.SrvOf(project, "prod", "", proxy), want)
	for range 2 {
		got, err := s.Get(ctx, ref)
		require.NoError(t, err)
		require.Equal(t, want, got.GetId())
		require.Equal(t, want+".srv.tau.example.io", got.GetFqdn())
	}
	got, err := s.Assign(ctx, &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: project, Environment: "prod", Shadow: "canary"}, Resource: proxy})
	require.NoError(t, err)
	require.Equal(t, mock.SrvOf(project, "prod", "canary", proxy), got.GetId())
	require.Equal(t, []string{project + "/prod/" + proxy, project + "/prod/canary/" + proxy}, m.Assigned())

	_, err = s.Assign(ctx, &cmv1.ResourceRef{Deployment: ref.GetDeployment(), Resource: "pgwire"})
	require.ErrorIs(t, err, cmclient.ErrBadDeployment)
	m.Fail(errors.New("gone"))
	_, err = s.Get(ctx, ref)
	require.Error(t, err)
	require.NotErrorIs(t, err, cmclient.ErrNotAssigned)
}
