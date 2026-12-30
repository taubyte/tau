package mock_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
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

// reachFor is how long a caller that must get through waits for a cm node it cannot
// reach yet: longer than the network's longest cut.
const reachFor = 3 * time.Second

// reaching is n, waiting for what it cannot reach yet as long as a caller that must
// get through does.
func reaching(n *servicetest.Instance) *servicetest.Instance {
	rpc.SetRetry(n.Node, rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: reachFor})
	return n
}

// intact is what step answers on a run the network between a and b carried without a
// fault. A run it faulted must have answered a code its caller sends again, and is
// run again.
func intact(t *testing.T, mn *peer.Mocknet, a, b libp2ppeer.ID, step func() error) error {
	t.Helper()
	for {
		before := mn.Faulted(a, b)
		err := step()
		if mn.Faulted(a, b) == before {
			return err
		}
		require.True(t, rpctest.SendAgain(err), "a call the network faulted answered %v", err)
	}
}

// inOrder reports whether got is some of sent, in the order sent, each perhaps heard
// more than once in a row as a read asked again is.
func inOrder(sent, got []string) bool {
	for _, g := range got {
		i := slices.Index(sent, g)
		if i < 0 {
			return false
		}
		sent = sent[i:]
	}
	return true
}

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
	reader := reaching(servicetest.New(t, mn, node))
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
	reader := reaching(servicetest.New(t, mn, node))
	servicetest.Finds(t, reader, cm.Protocol, node.ID())
	c, err := cmclient.New(reader).Certificates(cmclient.Config{Certificate: cmclient.CertificateConfig{Zone: "tau.example.io", ACME: certificate.ACME{Enabled: true}}})
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })

	certificate := func(name string) (tls.Certificate, error) {
		return rpctest.Again(t, func() (tls.Certificate, error) { return c.Certificate(t.Context(), name) })
	}
	forCertificate := func(d cmclient.Declared) error {
		return rpctest.Sent(t, func() error {
			_, err := c.ForCertificate(t.Context(), d)
			return err
		})
	}
	challenge := func(host, token string) (string, error) {
		return rpctest.Again(t, func() (string, error) { return c.Challenge(t.Context(), host, token) })
	}
	first := selfSigned(t, "a.tau.example.io")
	m.Issue("A.tau.example.io.", first)
	got, err := certificate("a.tau.example.io")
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
	require.NoError(t, forCertificate(declared(project, false, "shop.example.com")))
	require.Error(t, forCertificate(declared(project, true, "shop.example.com")), "an ordered certificate is not served as an upload")
	require.ErrorContains(t, forCertificate(declared(project, false, "shop.example.com", "api.example.com")), "does not cover api.example.com")
	require.Error(t, forCertificate(declared("other", false, "shop.example.com")), "another project's certificate is not this one's")
	require.Contains(t, m.Asked(), "certificate "+id)

	require.Contains(t, m.Asked(), "a.tau.example.io")

	// A READ BOUND TO A SESSION IS MADE TWICE, to see nothing changed while it was
	// bound, and is still one ask: the reader above holds a session by now. Only a
	// read the network carried whole says how many asks it made; one it faulted made
	// at most one.
	for i := 0; ; i++ {
		name := fmt.Sprintf("bound-%d.tau.example.io", i)
		m.Issue(name, selfSigned(t, name))
		before := mn.Faulted(reader.ID(), node.ID())
		_, err = c.Certificate(t.Context(), name)
		asks := 0
		for _, asked := range m.Asked() {
			if asked == name {
				asks++
			}
		}
		if mn.Faulted(reader.ID(), node.ID()) == before {
			require.NoError(t, err)
			require.Equal(t, 1, asks, "one Obtain is one ask")
			break
		}
		require.True(t, err == nil || rpctest.SendAgain(err), "a read the network faulted answered %v", err)
		require.LessOrEqual(t, asks, 1, "one Obtain is one ask")
	}

	// A REFUSAL is cm's Unavailable, as a call the network failed is: only a call the
	// network carried whole says which it was.
	m.Refuse("b.tau.example.io", "the CA is down")
	require.ErrorContains(t, intact(t, mn, reader.ID(), node.ID(), func() error {
		_, err := c.Certificate(t.Context(), "b.tau.example.io")
		return err
	}), "the CA is down")
	_, err = certificate("never.tau.example.io")
	require.Error(t, err)

	_, err = challenge("a.tau.example.io", "tok")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer)
	m.OpenChallenge("A.Tau.Example.IO.", "tok", "tok.thumb")
	answer, err := challenge("a.tau.example.io", "tok")
	require.NoError(t, err)
	require.Equal(t, "tok.thumb", answer)
	_, err = challenge("b.tau.example.io", "tok")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer, "another host")
	m.CloseChallenge("a.tau.example.io", "tok")
	_, err = challenge("a.tau.example.io", "tok")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer, "a challenge decided")

	conn, err := rpc.NewClient(reader.Host(), node.ID(), cm.Protocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	api := cmv1connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	certificateAt := func(req *cmv1.CertificateRequest) (*connect.Response[cmv1.Issued], error) {
		return rpctest.Again(t, func() (*connect.Response[cmv1.Issued], error) {
			return api.Certificate(t.Context(), connect.NewRequest(req))
		})
	}
	uploadTo := func(req *cmv1.UploadRequest) (*connect.Response[cmv1.Issued], error) {
		return rpctest.Again(t, func() (*connect.Response[cmv1.Issued], error) {
			return api.Upload(t.Context(), connect.NewRequest(req))
		})
	}
	ref := &cmv1.CertificateRef{Project: project, Id: id}
	held, err := certificateAt(&cmv1.CertificateRequest{Certificate: ref})
	require.NoError(t, err)
	require.Equal(t, id, held.Msg.GetCertificate().GetId())
	require.Equal(t, []string{"shop.example.com"}, held.Msg.GetNames())
	require.Positive(t, held.Msg.GetNotAfter())
	_, err = certificateAt(&cmv1.CertificateRequest{Certificate: ref, Provided: true})
	require.Error(t, err, "it was ordered, not uploaded")

	// AN UPLOAD is checked as cm checks one, and held as provided.
	upload := selfSigned(t, "up.example.com")
	_, err = uploadTo(&cmv1.UploadRequest{Certificate: ref, Chain: upload.Chain, Key: selfSigned(t, "up.example.com").Key, Names: []string{"up.example.com"}})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "a key that is not the leaf's")
	_, err = uploadTo(&cmv1.UploadRequest{Certificate: &cmv1.CertificateRef{Id: id}, Chain: upload.Chain, Key: upload.Key})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "no project")
	up, err := uploadTo(&cmv1.UploadRequest{Certificate: ref, Chain: upload.Chain, Key: upload.Key, Names: []string{"up.example.com"}})
	require.NoError(t, err)
	require.True(t, up.Msg.GetProvided())
	require.NoError(t, forCertificate(declared(project, true, "up.example.com")))
	_, err = certificateAt(&cmv1.CertificateRequest{Name: "never.example.com"})
	require.Error(t, err)

	m.Issue("bad.tau.example.io", mock.Issued{Chain: []byte("not pem")})
	held, err = certificateAt(&cmv1.CertificateRequest{Name: "bad.tau.example.io"})
	require.NoError(t, err)
	require.Zero(t, held.Msg.GetNotAfter(), "a chain that does not parse expires never")
	bad := selfSigned(t, "worse.tau.example.io")
	m.Issue("worse.tau.example.io", mock.Issued{Chain: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")}), Key: bad.Key})
	held, err = certificateAt(&cmv1.CertificateRequest{Name: "worse.tau.example.io"})
	require.NoError(t, err)
	require.Zero(t, held.Msg.GetNotAfter())

	// A FAILING CM answers Unavailable, as a call the network failed does.
	m.Fail(errors.New("gone"))
	require.ErrorContains(t, intact(t, mn, reader.ID(), node.ID(), func() error {
		_, err := c.Certificate(t.Context(), "c.tau.example.io")
		return err
	}), "gone")
	require.ErrorContains(t, intact(t, mn, reader.ID(), node.ID(), func() error {
		_, err := api.Challenge(t.Context(), connect.NewRequest(&cmv1.ChallengeRequest{Host: "a.tau.example.io", Token: "tok"}))
		return err
	}), "gone")
	err = intact(t, mn, reader.ID(), node.ID(), func() error {
		_, err := c.Challenge(t.Context(), "a.tau.example.io", "tok")
		return err
	})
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

	// WHAT THE MOCK HEARD is what was sent, in the order sent, on a run the network
	// carried whole; on one it faulted, some of it. A claim is a read, asked again
	// while it brought no answer, so the failing one is heard as often as the reader's
	// retry asks it, and on a faulted run any of them may be.
	sent := []string{project + " shop.example.com", "not a project shop.example.com", project + " ", project + " shop.example.com"}
	for {
		m.Fail(nil)
		from := len(m.Claims())
		before := mn.Faulted(reader.ID(), in.ID())
		c, claimed := d.Claim(t.Context(), project, "Shop.Example.COM.")
		_, noProject := d.Claim(t.Context(), "not a project", "shop.example.com")
		_, noName := d.Claim(t.Context(), project, "")
		m.Fail(errors.New("gone"))
		_, gone := d.Claim(t.Context(), project, "shop.example.com")
		heard := m.Claims()[from:]
		if mn.Faulted(reader.ID(), in.ID()) != before {
			require.True(t, inOrder(sent, heard), "the mock heard %v of %v", heard, sent)
			require.True(t, claimed == nil || rpc.Reads{}.Again(claimed), "%v", claimed)
			for _, refused := range []error{noProject, noName} {
				require.True(t, errors.Is(refused, cmclient.ErrBadClaim) || rpc.Reads{}.Again(refused), "%v", refused)
			}
			require.True(t, rpc.Reads{}.Again(gone), "%v", gone)
			continue
		}
		require.NoError(t, claimed)
		require.Regexp(t, `^[0-9a-f]{8}\.shop\.example\.com$`, c.GetEntry())
		require.Equal(t, "txt", c.GetType())
		require.Equal(t, mock.TokenOf(project, "shop.example.com"), c.GetToken())
		require.ErrorIs(t, noProject, cmclient.ErrBadClaim)
		require.ErrorIs(t, noName, cmclient.ErrBadClaim)
		require.ErrorContains(t, gone, "gone")
		require.Greater(t, len(heard), 3, "the failing claim was never asked")
		require.Equal(t, sent[:3], heard[:3])
		for _, asked := range heard[3:] {
			require.Equal(t, sent[3], asked, "only the failing claim is asked again")
		}
		return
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
	get := func(d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
		return rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Get(ctx, d) })
	}
	assign := func(g *cmclient.Generated, d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
		return rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Assign(ctx, d) })
	}

	_, err := get(prod)
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	for range 2 {
		d, err := assign(g, prod)
		require.NoError(t, err)
		label := mock.LabelOf(project, "prod", "")
		require.Equal(t, label, d.GetLabel())
		require.Equal(t, label+".g.example.io", d.GetFqdn())
	}
	d, err := assign(g, canary)
	require.NoError(t, err)
	require.Equal(t, mock.LabelOf(project, "prod", "canary"), d.GetLabel())
	read, err := get(canary)
	require.NoError(t, err)
	require.Equal(t, d.GetFqdn(), read.GetFqdn())
	require.Equal(t, []string{project + "/prod", project + "/prod/canary"}, m.Assigned())

	_, err = assign(g, &cmv1.DeploymentRef{Project: "not a project", Environment: "prod"})
	require.ErrorIs(t, err, cmclient.ErrBadDeployment)
	_, err = get(&cmv1.DeploymentRef{Project: project})
	require.ErrorIs(t, err, cmclient.ErrBadDeployment)
	m.Fail(errors.New("gone"))
	err = intact(t, mn, reader.ID(), in.ID(), func() error {
		_, err := g.Get(ctx, prod)
		return err
	})
	require.ErrorContains(t, err, "gone")
	require.NotErrorIs(t, err, cmclient.ErrNotAssigned)

	unzoned := mock.New(cmclient.Defaults())
	apart := servicetest.New(t, mn)
	apart.Start(t, service.CM, unzoned.On(apart.For(t, service.CM)))
	far := servicetest.New(t, mn, apart)
	servicetest.Finds(t, far, cmclient.Protocol, apart.ID())
	bare := cmclient.New(far).Generated()
	t.Cleanup(func() { bare.Close() })
	d, err = assign(bare, prod)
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
	get := func(r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
		return rpctest.Again(t, func() (*cmv1.SrvName, error) { return s.Get(ctx, r) })
	}
	assign := func(r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
		return rpctest.Again(t, func() (*cmv1.SrvName, error) { return s.Assign(ctx, r) })
	}

	_, err := get(ref)
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	want := m.AssignSrv(project, "prod", "", proxy)
	require.Equal(t, mock.SrvOf(project, "prod", "", proxy), want)
	for range 2 {
		got, err := get(ref)
		require.NoError(t, err)
		require.Equal(t, want, got.GetId())
		require.Equal(t, want+".srv.tau.example.io", got.GetFqdn())
	}
	got, err := assign(&cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: project, Environment: "prod", Shadow: "canary"}, Resource: proxy})
	require.NoError(t, err)
	require.Equal(t, mock.SrvOf(project, "prod", "canary", proxy), got.GetId())
	require.Equal(t, []string{project + "/prod/" + proxy, project + "/prod/canary/" + proxy}, m.Assigned())

	_, err = assign(&cmv1.ResourceRef{Deployment: ref.GetDeployment(), Resource: "pgwire"})
	require.ErrorIs(t, err, cmclient.ErrBadDeployment)
	m.Fail(errors.New("gone"))
	err = intact(t, mn, reader.ID(), in.ID(), func() error {
		_, err := s.Get(ctx, ref)
		return err
	})
	require.ErrorContains(t, err, "gone")
	require.NotErrorIs(t, err, cmclient.ErrNotAssigned)
}
