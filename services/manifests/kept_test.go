package manifests

import (
	"errors"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/services/manifests/client"
)

// fixed is a reader's manifests nodes, named.
type fixed struct {
	h   host.Host
	ids []libp2ppeer.ID
}

func (f fixed) Found() ([]libp2ppeer.ID, error) {
	if len(f.ids) == 0 {
		return nil, client.ErrNoManifests
	}
	return f.ids, nil
}

func (f fixed) Dial(id libp2ppeer.ID) (*client.Client, error) { return client.NewClient(f.h, id) }

// connected starts a manifests node on each of n nodes, links them and a reader, and
// connects every pair.
func connected(t testing.TB, mn *taupeer.Mocknet, n int) (registers []*node, services []Service, reader *node) {
	t.Helper()
	for range n {
		at := mockNode(t, mn)
		registers = append(registers, at)
	}
	reader = mockNode(t, mn)
	require.NoError(t, mn.LinkAll())
	all := append(append([]*node{}, registers...), reader)
	for i, a := range all {
		for _, b := range all[i+1:] {
			require.NoError(t, a.Host().Connect(t.Context(), libp2ppeer.AddrInfo{ID: b.ID(), Addrs: b.Host().Addrs()}))
		}
	}
	for _, at := range registers {
		s, err := New(at)
		require.NoError(t, err)
		t.Cleanup(func() { s.Close() })
		require.NoError(t, s.Start(t.Context()))
		services = append(services, s)
	}
	return registers, services, reader
}

// ids is the manifests nodes reader reads through.
func ids(reader *node, nodes []*node) fixed {
	out := fixed{h: reader.Host()}
	for _, n := range nodes {
		out.ids = append(out.ids, n.ID())
	}
	return out
}

// live waits for the reader to hold n sessions.
func live(t *testing.T, v *client.Views, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return v.Live() == n }, 30*time.Second, 20*time.Millisecond,
		"the reader never held %d sessions", n)
}

var watchedOnly = protocolcache.CacheLimits{Max: 1 << 10, Watched: time.Hour, Unwatched: time.Hour}

func claim(t *testing.T, s Service, project string, revision uint64, hosts ...string) {
	t.Helper()
	_, err := s.Local().Publish(t.Context(), client.Publication{
		Project: project, Environment: "prod", Revision: revision, Compiled: []byte(project), Hosts: hosts,
	})
	require.NoError(t, err)
}

func TestANameNobodyClaimedIsKeptUntilItIsClaimed(t *testing.T) {
	mn := peertest.Net(t)
	registers, services, reader := connected(t, mn, 1)
	v := client.NewViews(reader, ids(reader, registers), protocolcache.DefaultWatcherLimits, watchedOnly)
	t.Cleanup(func() { v.Close() })
	live(t, v, 1)

	_, _, err := v.ResolveHost(t.Context(), "new.example.com")
	require.ErrorIs(t, err, client.ErrNoHost)
	require.Equal(t, 1, v.Held().Hosts, "the absence is cached")

	// The budget is an hour: only manifests' word can make the claim visible.
	claim(t, services[0], "shop", 1, "new.example.com")
	require.Eventually(t, func() bool {
		project, _, err := v.ResolveHost(t.Context(), "New.Example.com.")
		return err == nil && project == "shop"
	}, 10*time.Second, 10*time.Millisecond)
}

func TestTwoRegisterNodesKeepAReaderWhenOneGoes(t *testing.T) {
	mn := peertest.Net(t)
	registers, services, reader := connected(t, mn, 2)
	v := client.NewViews(reader, ids(reader, registers), protocolcache.DefaultWatcherLimits, watchedOnly)
	t.Cleanup(func() { v.Close() })
	live(t, v, 2)

	names := []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com"}
	for _, name := range names {
		_, _, err := v.ResolveHost(t.Context(), name)
		require.ErrorIs(t, err, client.ErrNoHost)
	}

	// Claimed on one node: entries bound on the other are told once it merges.
	claim(t, services[0], "shop", 1, names...)
	require.Eventually(t, func() bool {
		for _, name := range names {
			if project, _, err := v.ResolveHost(t.Context(), name); err != nil || project != "shop" {
				return false
			}
		}
		return true
	}, 30*time.Second, 20*time.Millisecond, "every name was claimed, whichever node watched it")

	// One node goes: its answers go with it, and the reader reads on through the other.
	require.NoError(t, services[0].Close())
	live(t, v, 1)
	for _, name := range names {
		project, _, err := v.ResolveHost(t.Context(), name)
		require.NoError(t, err)
		require.Equal(t, "shop", project)
	}
}

func TestAViewAndTheFleetAreKeptUntilTheyMove(t *testing.T) {
	mn := peertest.Net(t)
	registers, services, reader := connected(t, mn, 1)
	reader.region = "region-1"
	v := client.NewViews(reader, ids(reader, registers), protocolcache.DefaultWatcherLimits, watchedOnly)
	t.Cleanup(func() { v.Close() })
	live(t, v, 1)

	publish := func(revision uint64, body string) {
		_, err := services[0].Local().Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: revision,
			Compiled: []byte(body), Views: []client.View{{Destination: "region-1", Compiled: []byte(body + " region-1")}}})
		require.NoError(t, err)
	}
	publish(1, "v1")
	p, err := v.Resolve(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(1), p.Revision)
	publish(2, "v2")
	require.Eventually(t, func() bool {
		p, err := v.Resolve(t.Context(), "shop", "prod")
		return err == nil && p.Revision == 2
	}, 10*time.Second, 10*time.Millisecond)
}

func TestAReadThatCouldNotLookKeepsNothing(t *testing.T) {
	mn := peertest.Net(t)
	registers, services, reader := connected(t, mn, 1)
	v := client.NewViews(reader, ids(reader, registers), protocolcache.DefaultWatcherLimits, watchedOnly)
	t.Cleanup(func() { v.Close() })
	live(t, v, 1)
	require.NoError(t, services[0].Close())

	_, _, err := v.ResolveHost(t.Context(), "shop.example.com")
	require.Error(t, err)
	require.False(t, errors.Is(err, client.ErrNoHost), "an unreachable register is no absence")
	require.Zero(t, v.Held().Hosts)
}

func TestAReaderWithNoRegisterAnywhereIsRefusedByName(t *testing.T) {
	mn := peertest.Net(t)
	v := client.NewViews(mockNode(t, mn), fixed{}, protocolcache.DefaultWatcherLimits, client.ViewsLimits)
	t.Cleanup(func() { v.Close() })
	_, _, err := v.ResolveHost(t.Context(), "shop.example.com")
	require.ErrorIs(t, err, service.ErrNoneRuns)
}

func TestAnAnswerKeptBeforeAnySessionIsReadAgainOnceOneIsLive(t *testing.T) {
	mn := peertest.Net(t)
	registers, services, reader := connected(t, mn, 1)
	v := client.NewViews(reader, ids(reader, registers), protocolcache.DefaultWatcherLimits, watchedOnly)
	t.Cleanup(func() { v.Close() })

	// The first read opens the watcher and does not wait for it.
	_, _, err := v.ResolveHost(t.Context(), "early.example.com")
	require.ErrorIs(t, err, client.ErrNoHost)
	live(t, v, 1)

	claim(t, services[0], "shop", 1, "early.example.com")
	require.Eventually(t, func() bool {
		project, _, err := v.ResolveHost(t.Context(), "early.example.com")
		return err == nil && project == "shop"
	}, 5*time.Second, 10*time.Millisecond, "an answer kept unwatched for an hour is read again, and watched, once a session is live")
}

// told is a reader told each change of what it keeps.
type told chan struct{}

func (t told) Changed() {
	select {
	case t <- struct{}{}:
	default:
	}
}

// Which deployments are placed in the region is kept until it changes, and a reader
// that asked is told when it does: a deployment placed there, and one withdrawn.
func TestTheRegionsDeploymentsAreKeptAndAReaderIsToldTheyChanged(t *testing.T) {
	mn := peertest.Net(t)
	registers, services, reader := connected(t, mn, 1)
	reader.region = "region-1"
	v := client.NewViews(reader, ids(reader, registers), protocolcache.DefaultWatcherLimits, watchedOnly)
	t.Cleanup(func() { v.Close() })
	changes := make(told, 1)
	v.Tell(changes)
	live(t, v, 1)

	as, err := v.Assigned(t.Context())
	require.NoError(t, err)
	require.Empty(t, as)
	require.Equal(t, 1, v.Held().Assigned, "the answer is kept")

	publish := func(revision uint64, views []client.View) {
		_, err := services[0].Local().Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: revision, Compiled: []byte("shop"), Views: views})
		require.NoError(t, err)
	}
	toldOnce := func(why string) {
		t.Helper()
		select {
		case <-changes:
		case <-time.After(10 * time.Second):
			t.Fatal(why)
		}
	}

	publish(1, []client.View{{Destination: "region-1", Compiled: []byte("shop region-1")}})
	toldOnce("the reader was not told a deployment was placed in its region")
	as, err = v.Assigned(t.Context())
	require.NoError(t, err)
	require.Len(t, as, 1)
	require.Equal(t, "shop", as[0].Project)

	publish(2, []client.View{})
	toldOnce("the reader was not told the deployment was withdrawn")
	require.Eventually(t, func() bool {
		as, err := v.Assigned(t.Context())
		return err == nil && len(as) == 0
	}, 10*time.Second, 10*time.Millisecond)
}
