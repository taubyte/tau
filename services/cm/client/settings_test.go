package client_test

import (
	"context"
	"errors"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
)

// node is an instance running the mocked cm a test gives it, and finding the peers
// its finding names.
type node struct {
	peer.Node
	*service.Served
	finding finding
}

func newNode(t *testing.T, mn *peer.Mocknet, cm ...*cmmock.CM) *node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	n := &node{Node: p}
	n.Served = service.NewServed(p.Host(), &n.finding)
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	for _, c := range cm {
		on := c.On(n)
		require.NoError(t, on.Start(t.Context()))
		t.Cleanup(func() { on.Close() })
	}
	return n
}

func (n *node) Peer() peer.Node          { return n.Node }
func (*node) Running() []service.Running { return nil }
func (*node) Config(any) error           { return nil }
func (*node) Root() string               { return "" }
func (*node) Cloud() string              { return "settings-test" }
func (*node) Region() string             { return "" }
func (*node) Now() time.Time             { return time.Now() }

var _ service.Host = (*node)(nil)

// finding is discovery naming the peers it is given.
type finding []libp2ppeer.ID

func (f *finding) Find(protocol.ID) discovery.Resolver { return discovery.Static(*f...) }

func region(r, k int) client.Region {
	s := client.Defaults()
	s.StorageReplicas, s.StorageBarrier = r, k
	return s
}

func TestTheDefaultsAreWhatARegionNobodySetComputesWith(t *testing.T) {
	d := client.Defaults()
	require.Equal(t, 2, d.Replication, "one copy of a database dies with its node")
	require.Equal(t, 3, d.StorageReplicas)
	require.Equal(t, 2, d.StorageBarrier)
	require.LessOrEqual(t, d.StorageBarrier, d.StorageReplicas)
	require.Zero(t, d.Retention, "the database's own T")
	require.Equal(t, 3, d.Revisions, "a deployment can roll back twice")
}

func TestCmOnTheSameNodeIsRead(t *testing.T) {
	mn := peertest.Net(t)
	cm := cmmock.New(region(5, 3))
	c := client.SettingsOn(newNode(t, mn, cm))
	t.Cleanup(func() { c.Close() })

	got, err := c.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, region(5, 3), got)
}

func TestCmOnAnotherNodeIsReadOverItsProtocol(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	cm := cmmock.New(region(4, 2))
	far := newNode(t, mn, cm)

	near := newNode(t, mn)
	near.finding = finding{far.ID()}
	require.NoError(t, mn.LinkAll())
	require.NoError(t, near.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: far.ID(), Addrs: far.Host().Addrs()}))

	c := client.SettingsOn(near)
	t.Cleanup(func() { c.Close() })
	got, err := c.Settings(ctx)
	require.NoError(t, err)
	require.Equal(t, region(4, 2), got)
}

// Every duration crosses the wire to the millisecond, so a region's sub-second
// settings are read as they were set.
func TestTheSettingsCrossTheWireToTheMillisecond(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	set := client.Defaults()
	set.Retention = 72*time.Hour + 250*time.Millisecond
	set.Retentions = map[string]time.Duration{"manifests": 96*time.Hour + 5*time.Millisecond}
	set.PlacementStale, set.PlacementGone = 300*time.Millisecond, 600*time.Millisecond
	set.Revisions = 7
	cm := cmmock.New(set)
	far := newNode(t, mn, cm)

	near := newNode(t, mn)
	near.finding = finding{far.ID()}
	require.NoError(t, mn.LinkAll())
	require.NoError(t, near.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: far.ID(), Addrs: far.Host().Addrs()}))

	c := client.SettingsOn(near)
	t.Cleanup(func() { c.Close() })
	got, err := client.Retention{Source: c, Service: "vault"}.Retention(ctx)
	require.NoError(t, err)
	require.Equal(t, set.Retention, got, "a service the region names no T for keeps the region's")
	got, err = client.Retention{Source: c, Service: "manifests"}.Retention(ctx)
	require.NoError(t, err)
	require.Equal(t, 96*time.Hour+5*time.Millisecond, got, "a service keeps its own T")
	region, err := c.Settings(ctx)
	require.NoError(t, err)
	require.Equal(t, set, region)
}

func TestNoCmInReachIsAnErrorAndNeverTheDefaults(t *testing.T) {
	mn := peertest.Net(t)
	near := newNode(t, mn)
	near.finding = finding{}
	c := client.SettingsOn(near)
	t.Cleanup(func() { c.Close() })

	_, err := client.Retention{Source: c, Service: "vault"}.Retention(t.Context())
	require.Error(t, err, "a T nobody answered is not the default")
	_, err = c.Settings(t.Context())
	require.Error(t, err, "a reader that never heard cm computed with numbers it guessed")
}

func TestWaitReturnsOnceCmAnswers(t *testing.T) {
	mn := peertest.Net(t)
	cm := cmmock.New(region(3, 2))
	cm.Fail(errors.New("not up yet"))
	c := client.SettingsOn(newNode(t, mn, cm))
	t.Cleanup(func() { c.Close() })

	go func() {
		time.Sleep(500 * time.Millisecond)
		cm.Fail(nil)
	}()
	got, err := c.Wait(t.Context())
	require.NoError(t, err)
	require.Equal(t, 3, got.StorageReplicas)
}

func TestWaitGivesUpWithItsContext(t *testing.T) {
	mn := peertest.Net(t)
	cm := cmmock.New(region(3, 2))
	cm.Fail(errors.New("never up"))
	c := client.SettingsOn(newNode(t, mn, cm))
	t.Cleanup(func() { c.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, err := c.Wait(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestACmThatCannotAnswerIsUnavailableOnTheWire(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	cm := cmmock.New(region(3, 2))
	cm.Fail(errors.New("its store is gone"))
	far := newNode(t, mn, cm)

	near := newNode(t, mn)
	near.finding = finding{far.ID()}
	require.NoError(t, mn.LinkAll())
	require.NoError(t, near.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: far.ID(), Addrs: far.Host().Addrs()}))

	c := client.SettingsOn(near)
	t.Cleanup(func() { c.Close() })
	_, err := c.Settings(ctx)
	require.ErrorContains(t, err, "its store is gone")
}
