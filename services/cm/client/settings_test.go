package client_test

import (
	"context"
	"errors"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
)

// newNode is an instance running the mocked cm a test gives it.
func newNode(t *testing.T, mn *peer.Mocknet, cm ...*cmmock.CM) *servicetest.Instance {
	t.Helper()
	n := servicetest.New(t, mn)
	for _, c := range cm {
		n.Start(t, service.CM, c.On(n.For(t, service.CM)))
	}
	return n
}

// beside is a node running no cm, once its discovery finds far's.
func beside(t *testing.T, mn *peer.Mocknet, far *servicetest.Instance) *servicetest.Instance {
	t.Helper()
	near := servicetest.New(t, mn, far)
	servicetest.Finds(t, near, client.Protocol, far.ID())
	return near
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
	require.Equal(t, 3, d.RegistryReplicas)
	require.Equal(t, 2, d.RegistryBarrier, "a keep returns once losing one holder loses nothing")
	require.LessOrEqual(t, d.RegistryBarrier, d.RegistryReplicas)
	require.Equal(t, 10, d.ArtifactVersions)
	require.Equal(t, int64(20<<30), d.ArtifactSize)
	require.Zero(t, d.Retention, "the database's own T")
	require.Equal(t, 3, d.Revisions, "a deployment can roll back twice")
}

func TestCmOnTheSameNodeIsRead(t *testing.T) {
	mn := peertest.Net(t)
	cm := cmmock.New(region(5, 3))
	c := client.New(newNode(t, mn, cm)).Settings()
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

	c := client.New(beside(t, mn, far)).Settings()
	t.Cleanup(func() { c.Close() })
	got, err := rpctest.Again(t, func() (client.Region, error) { return c.Settings(ctx) })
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

	c := client.New(beside(t, mn, far)).Settings()
	t.Cleanup(func() { c.Close() })
	got, err := rpctest.Again(t, func() (time.Duration, error) { return client.Retention{Source: c, Service: "vault"}.Retention(ctx) })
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
	c := client.New(newNode(t, mn)).Settings()
	t.Cleanup(func() { c.Close() })

	_, err := client.Retention{Source: c, Service: "vault"}.Retention(t.Context())
	require.Error(t, err, "a T nobody answered is not the default")
	_, err = c.Settings(t.Context())
	require.Error(t, err, "a reader that never heard cm computed with numbers it guessed")
}

// Known asks once and never waits: with no cm in reach it is an error at once, where
// Settings waits out its retries.
func TestKnownNeverWaitsForCm(t *testing.T) {
	mn := peertest.Net(t)
	c := client.New(newNode(t, mn)).Settings()
	t.Cleanup(func() { c.Close() })
	began := time.Now()
	_, err := c.Known(t.Context())
	require.Error(t, err)
	require.Less(t, time.Since(began), 10*time.Second, "it waited for cm")

	cm := cmmock.New(region(4, 2))
	c = client.New(beside(t, mn, newNode(t, mn, cm))).Settings()
	t.Cleanup(func() { c.Close() })
	got, err := rpctest.Again(t, func() (client.Region, error) { return c.Known(t.Context()) })
	require.NoError(t, err)
	require.Equal(t, region(4, 2), got)
	cm.Fail(errors.New("down"))
	got, err = c.Known(t.Context())
	require.NoError(t, err, "what it heard is kept")
	require.Equal(t, region(4, 2), got)
}

func TestWaitReturnsOnceCmAnswers(t *testing.T) {
	mn := peertest.Net(t)
	cm := cmmock.New(region(3, 2))
	cm.Fail(errors.New("not up yet"))
	c := client.New(newNode(t, mn, cm)).Settings()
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
	c := client.New(newNode(t, mn, cm)).Settings()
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

	near := beside(t, mn, far)
	c := client.New(near).Settings()
	t.Cleanup(func() { c.Close() })
	err := intact(t, mn, near.ID(), far.ID(), func() error {
		_, err := c.Settings(ctx)
		return err
	})
	require.ErrorContains(t, err, "its store is gone")
}
