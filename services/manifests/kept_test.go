package manifests

import (
	"errors"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/services/manifests/client"
)

// connected starts a manifests node on each of n nodes, links them and a reader,
// connects every pair, and waits until the reader's discovery finds them all.
func connected(t testing.TB, mn *taupeer.Mocknet, n int) (services []Service, reader *node) {
	t.Helper()
	services, reader, _ = connectedOn(t, mn, n)
	return services, reader
}

// connectedOn is connected, and the nodes manifests runs on.
func connectedOn(t testing.TB, mn *taupeer.Mocknet, n int) (services []Service, reader *node, registers []*node) {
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
	var ids []libp2ppeer.ID
	for _, at := range registers {
		ids = append(ids, at.ID())
	}
	servicetest.Finds(t, reader, client.Protocol, ids...)
	return services, reader, registers
}

// faultsAmong is how many faults mn has made between any two of nodes. It only grows.
func faultsAmong(mn *taupeer.Mocknet, nodes ...*node) uint64 {
	var n uint64
	for i, a := range nodes {
		for _, b := range nodes[i+1:] {
			n += mn.Faulted(a.ID(), b.ID())
		}
	}
	return n
}

// viewsOf is manifests as reader reads it in region, keeping what no session
// watches for an hour, so only manifests' word changes what it keeps.
func viewsOf(t testing.TB, reader *node, region string) *client.Views {
	v := client.New(reader).ViewsWithin(region, watchedOnly)
	t.Cleanup(func() { v.Close() })
	return v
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

// hostOf is the project v says answers on name, asked again while the answer says to.
func hostOf(t *testing.T, v *client.Views, name string) (string, error) {
	t.Helper()
	o, err := rpctest.Again(t, func() (owner, error) {
		project, environment, err := v.ResolveHost(t.Context(), name)
		return owner{project, environment}, err
	})
	return o.project, err
}

// A session the network cuts ends, and what was kept through it goes with it, so how
// much a reader holds is checked only on a run the network carried intact.
func TestANameNobodyClaimedIsKeptUntilItIsClaimed(t *testing.T) {
	runs(t, func(t *testing.T) bool {
		mn := peertest.Net(t)
		services, reader, registers := connectedOn(t, mn, 1)
		nodes := append(registers, reader)
		v := viewsOf(t, reader, "")
		live(t, v, 1)
		before := faultsAmong(mn, nodes...)

		_, err := hostOf(t, v, "new.example.com")
		require.ErrorIs(t, err, client.ErrNoHost)
		if held := v.Held().Hosts; faultsAmong(mn, nodes...) == before {
			require.Equal(t, 1, held, "the absence is cached")
		}

		// The budget is an hour: only manifests' word can make the claim visible.
		claim(t, services[0], "shop", 1, "new.example.com")
		require.Eventually(t, func() bool {
			project, _, err := v.ResolveHost(t.Context(), "New.Example.com.")
			return err == nil && project == "shop"
		}, 10*time.Second, 10*time.Millisecond)
		return faultsAmong(mn, nodes...) == before
	})
}

func TestTwoRegisterNodesKeepAReaderWhenOneGoes(t *testing.T) {
	mn := peertest.Net(t)
	services, reader := connected(t, mn, 2)
	v := viewsOf(t, reader, "")
	live(t, v, 2)

	names := []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com"}
	for _, name := range names {
		_, err := hostOf(t, v, name)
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
		project, err := hostOf(t, v, name)
		require.NoError(t, err)
		require.Equal(t, "shop", project)
	}
}

func TestAViewAndTheFleetAreKeptUntilTheyMove(t *testing.T) {
	mn := peertest.Net(t)
	services, reader := connected(t, mn, 1)
	v := viewsOf(t, reader, "region-1")
	live(t, v, 1)

	publish := func(revision uint64, body string) {
		_, err := services[0].Local().Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: revision,
			Compiled: []byte(body), Views: []client.View{{Destination: "region-1", Compiled: []byte(body + " region-1")}}})
		require.NoError(t, err)
	}
	publish(1, "v1")
	p, err := rpctest.Again(t, func() (client.Pointer, error) { return v.Resolve(t.Context(), "shop", "prod") })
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
	services, reader := connected(t, mn, 1)
	v := viewsOf(t, reader, "")
	live(t, v, 1)
	require.NoError(t, services[0].Close())

	_, _, err := v.ResolveHost(t.Context(), "shop.example.com")
	require.Error(t, err)
	require.False(t, errors.Is(err, client.ErrNoHost), "an unreachable register is no absence")
	require.Zero(t, v.Held().Hosts)
}

func TestAReaderWithNoRegisterAnywhereIsRefusedByName(t *testing.T) {
	mn := peertest.Net(t)
	v := client.New(mockNode(t, mn)).Views("")
	t.Cleanup(func() { v.Close() })
	_, _, err := v.ResolveHost(t.Context(), "shop.example.com")
	require.ErrorIs(t, err, service.ErrNoneRuns)
}

func TestAnAnswerKeptBeforeAnySessionIsReadAgainOnceOneIsLive(t *testing.T) {
	mn := peertest.Net(t)
	services, reader := connected(t, mn, 1)
	v := viewsOf(t, reader, "")

	// The first read opens the watcher and does not wait for it.
	_, err := hostOf(t, v, "early.example.com")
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
//
// A session the network cuts ends and tells the reader too, of everything it kept:
// the reader reads again what it is told of, so what it reads stays right, and how
// much it holds is checked only on a run the network carried intact.
func TestTheRegionsDeploymentsAreKeptAndAReaderIsToldTheyChanged(t *testing.T) {
	runs(t, func(t *testing.T) bool {
		mn := peertest.Net(t)
		services, reader, registers := connectedOn(t, mn, 1)
		nodes := append(registers, reader)
		v := viewsOf(t, reader, "region-1")
		changes := make(told, 1)
		v.Tell(changes)
		live(t, v, 1)
		before := faultsAmong(mn, nodes...)
		assigned := func() ([]client.Assignment, error) {
			return rpctest.Again(t, func() ([]client.Assignment, error) { return v.Assigned(t.Context()) })
		}

		as, err := assigned()
		require.NoError(t, err)
		require.Empty(t, as)
		if held := v.Held().Assigned; faultsAmong(mn, nodes...) == before {
			require.Equal(t, 1, held, "the answer is kept")
		}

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
		as, err = assigned()
		require.NoError(t, err)
		require.Len(t, as, 1)
		require.Equal(t, "shop", as[0].Project)

		publish(2, []client.View{})
		toldOnce("the reader was not told the deployment was withdrawn")
		require.Eventually(t, func() bool {
			as, err := v.Assigned(t.Context())
			return err == nil && len(as) == 0
		}, 10*time.Second, 10*time.Millisecond)
		return faultsAmong(mn, nodes...) == before
	})
}
