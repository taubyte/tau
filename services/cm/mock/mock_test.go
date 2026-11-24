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
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/cm/settings"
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
	cm := mock.New(settings.Defaults())
	got, err := cm.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, settings.Defaults(), got)

	changed := settings.Defaults()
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
	n := node{Node: p, Served: service.NewServed(p.Host(), nil, rpc.Retry{For: 50 * time.Millisecond})}
	cm := mock.New(settings.Defaults()).On(n)
	require.Equal(t, mock.Descriptor, cm.Descriptor())
	require.NoError(t, cm.Close(), "closing one never started")
	require.NoError(t, cm.Start(t.Context()))
	require.Contains(t, p.Host().Mux().Protocols(), settings.Protocol)
	served, ok := n.Local(settings.Protocol)
	require.True(t, ok, "the node it started on does not serve cm's protocol with it")
	require.Same(t, cm, served)
	require.NoError(t, cm.Close())
}

// read is the region's settings as a reader on mn finds them through the settings
// client, with node the one serving them.
func read(t *testing.T, mn *peer.Mocknet, node *servicetest.Instance) settings.Region {
	t.Helper()
	reader := servicetest.New(t, mn, node)
	c := settings.On(servicetest.As(reader, "reader"))
	t.Cleanup(func() { c.Close() })
	var got settings.Region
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
	mocked.Start(t, service.CM, mock.New(settings.Defaults()).On(mocked.For(t, service.CM)))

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
	m := mock.New(settings.Defaults())
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, m.On(node.For(t, service.CM)))
	reader := servicetest.New(t, mn, node)
	require.Eventually(t, func() bool { return len(reader.Find(cm.Protocol).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
	c, err := cm.NewClient(reader.Host(), cm.On(servicetest.As(reader, "reader")), cm.Config{Certificate: cm.CertificateConfig{Zone: "tau.example.io", ACME: certificate.ACME{Enabled: true}}})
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

	custom := selfSigned(t, "shop.example.com")
	custom.Project, custom.Zone = "shop", "example.com"
	m.Issue("shop.example.com", custom)
	_, err = c.ForProject(t.Context(), "shop", "example.com", "shop.example.com")
	require.NoError(t, err)
	_, err = c.ForProject(t.Context(), "other", "example.com", "shop.example.com")
	require.Error(t, err, "another project's name is not issued to this one")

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

	m.Thumbprint("thumb")
	answer, ok := c.Challenge("tok")
	require.True(t, ok)
	require.Equal(t, "tok.thumb", answer)

	conn, err := rpc.NewClient(reader.Host(), node.ID(), cm.Protocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	api := cmv1connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	held, err := api.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Name: "shop.example.com"}))
	require.NoError(t, err)
	require.Equal(t, "shop", held.Msg.GetProject())
	require.Positive(t, held.Msg.GetNotAfter())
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
	_, err = api.Thumbprint(t.Context(), connect.NewRequest(&cmv1.Empty{}))
	require.ErrorContains(t, err, "gone")
}

// The mock signs a claim for a project's name at the entry cm names it under,
// refuses one for no project, and fails as a test says.
func TestTheMockClaimsWhatItIsAskedAndRefusesTheRest(t *testing.T) {
	const project = "01a1e69d-9222-7cb7-aec1-eadfffd7ac13"
	m := mock.New(settings.Defaults())
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	in.Start(t, service.CM, m.On(in.For(t, service.CM)))
	reader := servicetest.New(t, mn, in)
	require.Eventually(t, func() bool { return len(reader.Find(settings.Protocol).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
	d, err := cm.NewDomains(reader.Host(), cm.On(servicetest.As(reader, "reader")))
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })

	c, err := d.Claim(t.Context(), project, "Shop.Example.COM.")
	require.NoError(t, err)
	require.Regexp(t, `^[0-9a-f]{8}\.shop\.example\.com$`, c.GetEntry())
	require.Equal(t, "txt", c.GetType())
	require.Equal(t, mock.TokenOf(project, "shop.example.com"), c.GetToken())

	_, err = d.Claim(t.Context(), "not a project", "shop.example.com")
	require.ErrorIs(t, err, cm.ErrBadClaim)
	_, err = d.Claim(t.Context(), project, "")
	require.ErrorIs(t, err, cm.ErrBadClaim)
	m.Fail(errors.New("gone"))
	_, err = d.Claim(t.Context(), project, "shop.example.com")
	require.Error(t, err)
	require.Equal(t, []string{project + " shop.example.com", "not a project shop.example.com", project + " ", project + " shop.example.com"}, m.Claims())
}

// The mock allocates in the zone it was told, to the first project asking, and
// refuses as a test says.
func TestTheMockAllocatesWhatItIsAskedAndRefusesTheRest(t *testing.T) {
	const project, other = "01a1e69d-9222-7cb7-aec1-eadfffd7ac13", "01a1e69d-9222-7cb7-aec1-eadfffd7ac14"
	m := mock.New(settings.Defaults())
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	in.Start(t, service.CM, m.On(in.For(t, service.CM)))
	reader := servicetest.New(t, mn, in)
	require.Eventually(t, func() bool { return len(reader.Find(settings.Protocol).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
	a, err := cm.NewAllocator(reader.Host(), cm.On(servicetest.As(reader, "reader")))
	require.NoError(t, err)
	t.Cleanup(func() { a.Close() })

	label := schema.ProjectLabel(project)
	_, err = a.Allocate(t.Context(), project, []string{"api." + label})
	require.ErrorContains(t, err, mock.ErrNoZone.Error(), "a mock told no zone is a cloud naming none")

	m.Zone("Tau.Example.IO.")
	got, err := a.Allocate(t.Context(), project, []string{"API." + label})
	require.NoError(t, err)
	require.Equal(t, []string{"api." + label + ".tau.example.io"}, got)
	require.Equal(t, project, m.Held("api."+label+".tau.example.io"))

	m.Hold("shop."+label+".tau.example.io", other)
	_, err = a.Allocate(t.Context(), project, []string{"new." + label, "shop." + label, "last." + label})
	require.ErrorIs(t, err, cm.ErrTaken)
	require.Equal(t, project, m.Held("new."+label+".tau.example.io"), "the names before a refused one are held, as cm holds them")
	require.Empty(t, m.Held("last."+label+".tau.example.io"), "the names after it are not asked for")

	for asker, name := range map[string]string{"not a project": "api." + label, other: "api." + label, project: "a/b." + label} {
		_, err = a.Allocate(t.Context(), asker, []string{name})
		require.ErrorIs(t, err, cm.ErrNotGenerated, name)
	}

	m.Fail(errors.New("gone"))
	_, err = a.Allocate(t.Context(), project, []string{"api." + label})
	require.ErrorContains(t, err, "gone")
}
