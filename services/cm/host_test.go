package cm

import (
	"context"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/raft"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/keyring"
)

// instance is what cm starts on: a peer, a directory, its config.
type instance struct {
	peer.Node
	*service.Served
	root   string
	config func(into any) error
}

func (i instance) Peer() peer.Node          { return i.Node }
func (instance) Running() []service.Running { return nil }
func (instance) Cloud() string              { return "cm-test" }
func (instance) Region() string             { return "" }
func (instance) Now() time.Time             { return time.Now() }
func (i instance) Root() string             { return i.root }
func (i instance) Config(into any) error {
	if i.config == nil {
		return nil
	}
	return i.config(into)
}

var _ service.Host = instance{}

func newInstance(t *testing.T, mn *peer.Mocknet, root string) instance {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	return instance{Node: p, Served: service.NewServed(p.Host(), nil), root: root}
}

func TestACloudWithNoZoneKeepsNoStore(t *testing.T) {
	mn := peertest.Net(t)
	s, err := New(newInstance(t, mn, t.TempDir()))
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	require.Nil(t, s.Store(), "nothing to keep certificates for")
	require.Nil(t, cmclient.On(instance{}).Peers(), "nor any node, with no directory to ask")

	i := newInstance(t, mn, t.TempDir())
	i.config = func(into any) error {
		*into.(*cmclient.HostConfig) = cmclient.HostConfig{CM: cmclient.Config{Certificate: cmclient.CertificateConfig{ACME: pkgcertificate.ACME{Enabled: true}}}}
		return nil
	}
	require.ErrorIs(t, refusal(t, i), cmclient.ErrNoZone, "a cloud issuing certificates issues them for its zone")
}

// hosting is an instance with services beside cm.
type hosting struct {
	instance
	running []service.Running
}

func (h hosting) Running() []service.Running { return h.running }

// grouped is a zoned instance whose node opens raft groups, beside what else runs.
func grouped(i instance, also ...service.Running) hosting {
	return hosting{instance: i, running: append([]service.Running{{Service: raft.MockGroups{}}}, also...)}
}

func zoned(t *testing.T, mn *peer.Mocknet, cfg cmclient.Config) instance {
	t.Helper()
	i := newInstance(t, mn, t.TempDir())
	i.config = func(into any) error {
		*into.(*cmclient.HostConfig) = cmclient.HostConfig{CloudFqdn: "tau.example", CM: cfg}
		return nil
	}
	return i
}

func TestCMKeepsTheStoreWhereTheCloudNamesAZone(t *testing.T) {
	mn := peertest.Net(t)
	alone := grouped(zoned(t, mn, cmclient.Config{}))
	s, err := New(alone)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()), "its database on the node's raft groups")
	require.NotNil(t, s.Store())
	require.Equal(t, []libp2ppeer.ID{alone.ID()}, cmclient.On(alone).Peers(), "the node itself, which runs cm")

	require.ErrorContains(t, refusal(t, hosting{instance: zoned(t, mn, cmclient.Config{})}), "no raft groups")
	rootless := zoned(t, mn, cmclient.Config{})
	rootless.root = ""
	require.ErrorContains(t, refusal(t, grouped(rootless)), "no root")

	acme := pkgcertificate.ACME{Enabled: true}
	refused := grouped(zoned(t, mn, cmclient.Config{Certificate: cmclient.CertificateConfig{ACME: acme, Challenge: "tls-alpn-01"}}))
	require.Error(t, refusal(t, refused), "a challenge it does not answer")
}

// finding finds the peers it is given serving any protocol.
type finding []libp2ppeer.ID

func (f finding) Find(protocol.ID) discovery.Resolver { return discovery.Static(f...) }

// On the boot its node finds a genesis.yaml, cm keeps the domain key an operator
// brought, as the cloud's key, and says how many of its secrets are on genesis.
func TestCMKeepsTheDomainKeyGenesisYamlBringsIt(t *testing.T) {
	mn := peertest.Net(t)
	kr := servicetest.New(t, mn)
	k, err := keyring.New(kr.For(t, keyring.Descriptor.Name))
	require.NoError(t, err)
	kr.Start(t, keyring.Descriptor.Name, k)
	domain, err := NewDomainKey()
	require.NoError(t, err)
	brought, broughtID, err := domainKind{}.Parse(domain)
	require.NoError(t, err)

	i := zoned(t, mn, cmclient.Config{})
	require.NoError(t, mn.LinkAll())
	require.NoError(t, i.Host().Connect(t.Context(), kr.Host().Peerstore().PeerInfo(kr.ID())))
	i.Served = service.NewServed(i.Host(), finding{kr.ID()})
	rpc.SetRetry(i.Node, rpc.Retry{For: 30 * time.Second})
	file := &genesis.File{Key: "unused", Secrets: map[string]map[string]string{Name: {DomainSecret: string(domain), "other": "x"}}}
	h := grouped(i, service.Running{Service: file})
	s, err := New(h)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))

	_, public, err := s.Store().signingKey(t.Context())
	require.NoError(t, err)
	require.Equal(t, brought.public, public, "cm signs with a key of its own over the one brought")
	id, _, err := s.Store().domain.Current(t.Context())
	require.NoError(t, err)
	require.Equal(t, broughtID, id)
}

// cm on a node that finds a genesis.yaml and reaches no keyring starts, and reads or
// mints none of its keys until what genesis carries is kept.
func TestCMMintsNoKeyBeforeWhatGenesisYamlGaveItIsKept(t *testing.T) {
	mn := peertest.Net(t)
	file := &genesis.File{Key: "unused", Secrets: map[string]map[string]string{Name: {DomainSecret: "key"}}}
	h := grouped(zoned(t, mn, cmclient.Config{}), service.Running{Service: file})
	s, err := New(h)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, _, err = s.Store().signingKey(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a domain key was read or minted before genesis.yaml's was kept")
}

// refusal is why cm does not run on h: what New or Start refuses, or nil.
func refusal(t *testing.T, h service.Host) error {
	t.Helper()
	s, err := New(h)
	if err != nil {
		return err
	}
	t.Cleanup(func() { s.Close() })
	return s.Start(t.Context())
}

func TestARegionKeepsTheRevisionsItsCMIsConfiguredWith(t *testing.T) {
	mn := peertest.Net(t)
	for _, c := range []struct {
		configured, kept int
	}{{0, cmclient.DefaultRevisions}, {5, 5}} {
		s, err := New(zoned(t, mn, cmclient.Config{Revisions: c.configured}))
		require.NoError(t, err)
		region, err := s.(*server).Settings(t.Context())
		require.NoError(t, err)
		require.Equal(t, c.kept, region.Revisions)
	}
}
