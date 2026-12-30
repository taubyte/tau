package client_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/protocolcache"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
)

const (
	shop   = "shop"
	region = "region-1"
	name   = "shop.example.com"
)

// cloud is manifests on a node of its own, holding shop's prod at revision 1, and a
// node running no manifests that finds it by discovery.
type cloud struct {
	node     *servicetest.Instance
	at       *servicetest.Instance
	register *manifeststest.Register
	mn       *peer.Mocknet
}

func served(t *testing.T) cloud {
	t.Helper()
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	register := manifeststest.Serve(t, at)
	n := servicetest.New(t, mn, at)
	servicetest.Finds(t, n, client.Protocol, at.ID())
	register.Publish(t, revision(1))
	return cloud{node: n, at: at, register: register, mn: mn}
}

// faults is how many faults the network has made between the reader's node and
// manifests'. It only grows.
func (c cloud) faults() uint64 { return c.mn.Faulted(c.node.ID(), c.at.ID()) }

// maxRuns bounds untilIntact: a network that faults every run of a step this small is
// broken, not unlucky.
const maxRuns = 20

// untilIntact runs step on a fresh cloud, each run a subtest of its own so the network
// faults it anew, until a run the network carried intact between the reader and
// manifests. faulted says whether the network has faulted the run so far: a session
// it cut ended, and what was kept through it went with it.
func untilIntact(t *testing.T, step func(t *testing.T, c cloud, faulted func() bool)) {
	t.Helper()
	for run := 1; run <= maxRuns; run++ {
		intact := false
		t.Run(fmt.Sprintf("run %d", run), func(t *testing.T) {
			c := served(t)
			before := c.faults()
			faulted := func() bool { return c.faults() != before }
			step(t, c, faulted)
			intact = !faulted()
		})
		if intact || t.Failed() {
			return
		}
	}
	t.Fatalf("the network faulted each of %d runs", maxRuns)
}

// owner is a name's deployment, as ResolveHost answers it.
type owner struct{ project, environment string }

// hostOf is ResolveHost's answer, asked again while it says to.
func hostOf(t *testing.T, resolve func() (string, string, error)) (owner, error) {
	t.Helper()
	return rpctest.Again(t, func() (owner, error) {
		project, environment, err := resolve()
		return owner{project, environment}, err
	})
}

// manifestOf is Manifest's answer, asked again while it says to.
func manifestOf(t *testing.T, read func() (client.Manifest, client.ObjectID, error)) (client.Revision, error) {
	t.Helper()
	return rpctest.Again(t, func() (client.Revision, error) {
		m, id, err := read()
		return client.Revision{Manifest: m, ID: id}, err
	})
}

// revision is shop's prod at rev, cut for region and answering on name there.
func revision(rev uint64) client.Publication {
	commit := fmt.Sprintf("c%d", rev)
	return client.Publication{
		Project: shop, Environment: "prod", Revision: rev, Compiled: []byte("whole " + commit),
		Hosts:  []string{name},
		Views:  []client.View{{Destination: region, Compiled: []byte(region + " " + commit), Hosts: []string{name}}},
		Builds: map[string]string{"res": commit},
	}
}

func TestTheTableIsManifestsWhereverDiscoveryFindsIt(t *testing.T) {
	c := served(t)
	table := client.New(c.node).Table()
	t.Cleanup(func() { table.Close() })

	id, err := rpctest.Again(t, func() (client.ObjectID, error) { return table.Publish(t.Context(), revision(2)) })
	require.NoError(t, err)
	at, ok := table.At()
	require.True(t, ok)
	require.Equal(t, c.at.ID(), at)

	environments, err := rpctest.Again(t, func() ([]string, error) { return table.Environments(t.Context(), shop) })
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, environments)

	p, err := rpctest.Again(t, func() (client.Pointer, error) { return table.Resolve(t.Context(), shop, "prod") })
	require.NoError(t, err)
	require.Equal(t, id, p.Address())
	require.Equal(t, uint64(2), p.Revision)
	require.Equal(t, map[string]string{"res": "c2"}, p.Builds)

	compiled, err := rpctest.Again(t, func() ([]byte, error) { return table.Object(t.Context(), id) })
	require.NoError(t, err)
	require.Equal(t, "whole c2", string(compiled))

	current, err := manifestOf(t, func() (client.Manifest, client.ObjectID, error) { return table.Manifest(t.Context(), shop, "prod") })
	require.NoError(t, err)
	m := current.Manifest
	require.Equal(t, id, m.Object)
	require.False(t, m.Whole)
	require.Equal(t, client.IDOf([]byte(region+" c2")), m.Views[region])
	require.Equal(t, []string{name}, m.Hosts[region])

	revisions, err := rpctest.Again(t, func() ([]client.Revision, error) { return table.Revisions(t.Context(), shop, "prod") })
	require.NoError(t, err)
	require.Len(t, revisions, 2)
	require.Equal(t, current, revisions[0], "the newest is the current one")
	require.Equal(t, uint64(1), revisions[1].Manifest.Revision)
	require.Equal(t, map[string]string{"res": "c1"}, revisions[1].Manifest.Builds)
}

func TestWhatTheTableRefusesComesBackAsManifestsOwnError(t *testing.T) {
	c := served(t)
	table := client.New(c.node).Table()
	t.Cleanup(func() { table.Close() })

	_, err := rpctest.Again(t, func() (client.Pointer, error) { return table.Resolve(t.Context(), shop, "staging") })
	require.ErrorIs(t, err, client.ErrNotPublished)
	_, err = manifestOf(t, func() (client.Manifest, client.ObjectID, error) { return table.Manifest(t.Context(), shop, "staging") })
	require.ErrorIs(t, err, client.ErrNotPublished)
	_, err = rpctest.Again(t, func() ([]client.Revision, error) { return table.Revisions(t.Context(), shop, "staging") })
	require.ErrorIs(t, err, client.ErrNotPublished)
	_, err = rpctest.Again(t, func() ([]byte, error) { return table.Object(t.Context(), client.IDOf([]byte("never published"))) })
	require.ErrorIs(t, err, client.ErrNoObject)
	_, err = rpctest.Again(t, func() ([]string, error) { return table.Environments(t.Context(), "") })
	require.ErrorIs(t, err, client.ErrNoProject)

	publish := func(p client.Publication) error {
		return rpctest.Sent(t, func() error {
			_, err := table.Publish(t.Context(), p)
			return err
		})
	}
	require.NoError(t, publish(revision(3)))
	require.ErrorIs(t, publish(revision(2)), client.ErrStaleRevision)
	require.ErrorIs(t, publish(client.Publication{Project: "impostor", Environment: "prod", Revision: 1, Compiled: []byte("x"), Hosts: []string{name}}), client.ErrHostClaimed)
}

func TestAManifestsNodeIsReadAtItsOwnAddress(t *testing.T) {
	c := served(t)
	_, err := client.New(c.node).At("")
	require.Error(t, err)

	r, err := client.New(c.node).At(c.at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })

	o, err := hostOf(t, func() (string, string, error) { return r.ResolveHost(t.Context(), name) })
	require.NoError(t, err)
	require.Equal(t, [2]string{shop, "prod"}, [2]string{o.project, o.environment})
	_, err = hostOf(t, func() (string, string, error) { return r.ResolveHost(t.Context(), "nobody.example.com") })
	require.ErrorIs(t, err, client.ErrNoHost)

	v, err := rpctest.Again(t, func() (client.ViewPointer, error) { return r.ResolveView(t.Context(), shop, "prod", region) })
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte(region+" c1")), v.Object)
	require.Equal(t, uint64(1), v.Revision)
	require.Equal(t, []string{name}, v.Hosts)
	require.Equal(t, map[string]string{"res": "c1"}, v.Builds)
	require.NotEmpty(t, v.Manifest)
	_, err = rpctest.Again(t, func() (client.ViewPointer, error) { return r.ResolveView(t.Context(), shop, "prod", "region-2") })
	require.ErrorIs(t, err, client.ErrNoView)

	assigned, err := rpctest.Again(t, func() ([]client.Assignment, error) { return r.Assigned(t.Context(), region) })
	require.NoError(t, err)
	require.Equal(t, []client.Assignment{{Project: shop, Environment: "prod", View: v}}, assigned)
	_, err = rpctest.Again(t, func() ([]client.Assignment, error) { return r.Assigned(t.Context(), "") })
	require.ErrorIs(t, err, client.ErrNoDestination)
}

func TestAReadersSessionIsOpenedAndReleasedThroughTheClient(t *testing.T) {
	c := served(t)
	r, err := client.New(c.node).At(c.at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })

	// A stream the network refuses is opened again, as a reader opens it.
	session, err := rpctest.Again(t, func() (string, error) {
		s, err := r.Watch(t.Context())
		if err != nil {
			return "", err
		}
		if !s.Receive() {
			return "", s.Err()
		}
		return s.Msg().GetReady().GetSession(), nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, session)
	require.NoError(t, rpctest.Sent(t, func() error { return r.Forget(t.Context(), session, []uint64{1}) }))
}

func TestViewsReadWhatTheirRegionHoldsAndKeepIt(t *testing.T) {
	untilIntact(t, func(t *testing.T, c cloud, faulted func() bool) {
		v := client.New(c.node).Views(region)
		t.Cleanup(func() { v.Close() })
		require.Eventually(t, func() bool { return v.Live() == 1 }, 10*time.Second, 10*time.Millisecond)

		p, err := rpctest.Again(t, func() (client.Pointer, error) { return v.Resolve(t.Context(), shop, "prod") })
		require.NoError(t, err)
		require.Equal(t, client.IDOf([]byte(region+" c1")), p.Object)
		require.Equal(t, []string{name}, p.Hosts)
		require.Equal(t, map[string]string{"res": "c1"}, p.Builds)

		compiled, err := rpctest.Again(t, func() ([]byte, error) { return v.Object(t.Context(), p.Object) })
		require.NoError(t, err)
		require.Equal(t, region+" c1", string(compiled))

		o, err := hostOf(t, func() (string, string, error) { return v.ResolveHost(t.Context(), " Shop.Example.COM. ") })
		require.NoError(t, err)
		require.Equal(t, [2]string{shop, "prod"}, [2]string{o.project, o.environment})

		assigned, err := rpctest.Again(t, func() ([]client.Assignment, error) { return v.Assigned(t.Context()) })
		require.NoError(t, err)
		require.Len(t, assigned, 1)
		require.Equal(t, p.Object, assigned[0].View.Object)

		_, err = hostOf(t, func() (string, string, error) { return v.ResolveHost(t.Context(), "nobody.example.com") })
		require.ErrorIs(t, err, client.ErrNoHost)
		_, err = rpctest.Again(t, func() (client.Pointer, error) { return v.Resolve(t.Context(), shop, "staging") })
		require.ErrorIs(t, err, client.ErrNotPublished)

		if held := v.Held(); !faulted() {
			require.Equal(t, client.Held{Hosts: 2, Views: 2, Assigned: 1}, held, "an absence is kept as an answer is")
		}
		require.Eventually(t, func() bool { return v.Live() == 1 }, 10*time.Second, 10*time.Millisecond)
	})
}

// A READ WHOSE ANSWER BROKE ON ITS WAY BACK IS ASKED AGAIN, through the table and
// through what a node keeps: manifests answered, and the one stream its answer came on
// reset after the answer's headers.
func TestAReadWhoseAnswerBrokeOnItsWayBackIsAskedAgain(t *testing.T) {
	c := served(t)
	rpc.SetRetry(c.node, rpc.Retry{First: 10 * time.Millisecond, For: 10 * time.Second})
	lossy, answers := rpctest.LoseOn(c.node, client.Protocol)
	table := client.New(lossy).Table()
	t.Cleanup(func() { table.Close() })

	answers.Next()
	p, err := table.Resolve(t.Context(), shop, "prod")
	require.NoError(t, err, "a read of the table whose answer was lost was not asked again")
	require.Equal(t, uint64(1), p.Revision)
	require.Equal(t, 1, answers.Lost())

	v := client.New(lossy).Views(region)
	t.Cleanup(func() { v.Close() })
	require.Eventually(t, func() bool { return v.Live() == 1 }, 10*time.Second, 10*time.Millisecond)
	answers.Next()
	project, environment, err := v.ResolveHost(t.Context(), name)
	require.NoError(t, err, "a kept read whose answer was lost was not asked again")
	require.Equal(t, [2]string{shop, "prod"}, [2]string{project, environment})
	require.Equal(t, 2, answers.Lost())
}

// told counts what it is told.
type told struct{ times atomic.Int32 }

func (t *told) Changed() { t.times.Add(1) }

func TestViewsTellTheirReaderWhenAWatchedAnswerChanges(t *testing.T) {
	c := served(t)
	v := client.New(c.node).ViewsWithin(region, protocolcache.CacheLimits{Max: 16, Watched: time.Minute, Unwatched: time.Minute})
	t.Cleanup(func() { v.Close() })

	_, err := hostOf(t, func() (string, string, error) { return v.ResolveHost(t.Context(), "nobody.example.com") })
	require.ErrorIs(t, err, client.ErrNoHost)
	require.Eventually(t, func() bool { return v.Live() == 1 }, 10*time.Second, 10*time.Millisecond)

	to := &told{}
	v.Tell(to)
	p, err := rpctest.Again(t, func() (client.Pointer, error) { return v.Resolve(t.Context(), shop, "prod") })
	require.NoError(t, err)
	require.Equal(t, uint64(1), p.Revision)
	before := to.times.Load()

	c.register.Publish(t, revision(2))
	require.Eventually(t, func() bool { return to.times.Load() > before }, 10*time.Second, 10*time.Millisecond)
	p, err = rpctest.Again(t, func() (client.Pointer, error) { return v.Resolve(t.Context(), shop, "prod") })
	require.NoError(t, err)
	require.Equal(t, uint64(2), p.Revision, "what it was told of is read again")
}

func TestViewsKeepNoMoreAnswersOfAKindThanTheirLimit(t *testing.T) {
	untilIntact(t, func(t *testing.T, c cloud, faulted func() bool) {
		v := client.New(c.node).ViewsWithin(region, protocolcache.CacheLimits{Max: 1, Watched: time.Minute, Unwatched: time.Minute})
		t.Cleanup(func() { v.Close() })
		require.Eventually(t, func() bool { return v.Live() == 1 }, 10*time.Second, 10*time.Millisecond)

		for _, fqdn := range []string{name, "nobody.example.com", "other.example.com"} {
			hostOf(t, func() (string, string, error) { return v.ResolveHost(t.Context(), fqdn) })
		}
		held := v.Held()
		require.LessOrEqual(t, held.Hosts, 1)
		if !faulted() {
			require.Equal(t, client.Held{Hosts: 1}, held)
		}
	})
}

func TestViewsOfNoRegionReadTheDefaultRegion(t *testing.T) {
	c := served(t)
	c.register.Publish(t, client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("whole"),
		Views: []client.View{{Destination: schema.DefaultRegion, Compiled: []byte("default")}, {Destination: region, Compiled: []byte("elsewhere")}}})

	v := client.New(c.node).Views("")
	t.Cleanup(func() { v.Close() })
	p, err := rpctest.Again(t, func() (client.Pointer, error) { return v.Resolve(t.Context(), "blog", "prod") })
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte("default")), p.Object)
}

func TestAPublicationCrossesItsProtoAsItWasCut(t *testing.T) {
	for _, p := range []client.Publication{
		revision(1),
		{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("published whole")},
		{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("cut for nobody"), Views: []client.View{}},
	} {
		require.Equal(t, p, client.PublicationOf(p.Proto()))
	}
}

func TestDeploymentsAreOrderedByProjectThenEnvironment(t *testing.T) {
	require.Negative(t, client.Deployment{Project: "blog", Environment: "prod"}.Compare(client.Deployment{Project: "shop", Environment: "dev"}))
	require.Negative(t, client.Deployment{Project: "shop", Environment: "dev"}.Compare(client.Deployment{Project: "shop", Environment: "prod"}))
	require.Zero(t, client.Deployment{Project: "shop", Environment: "prod"}.Compare(client.Deployment{Project: "shop", Environment: "prod"}))
}
