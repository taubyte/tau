package client_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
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
}

func served(t *testing.T) cloud {
	t.Helper()
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	register := manifeststest.Serve(t, at)
	n := servicetest.New(t, mn, at)
	servicetest.Finds(t, n, client.Protocol, at.ID())
	register.Publish(t, revision(1))
	return cloud{node: n, at: at, register: register}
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

	id, err := table.Publish(t.Context(), revision(2))
	require.NoError(t, err)
	at, ok := table.At()
	require.True(t, ok)
	require.Equal(t, c.at.ID(), at)

	environments, err := table.Environments(t.Context(), shop)
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, environments)

	p, err := table.Resolve(t.Context(), shop, "prod")
	require.NoError(t, err)
	require.Equal(t, id, p.Address())
	require.Equal(t, uint64(2), p.Revision)
	require.Equal(t, map[string]string{"res": "c2"}, p.Builds)

	compiled, err := table.Object(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, "whole c2", string(compiled))

	m, manifest, err := table.Manifest(t.Context(), shop, "prod")
	require.NoError(t, err)
	require.Equal(t, id, m.Object)
	require.False(t, m.Whole)
	require.Equal(t, client.IDOf([]byte(region+" c2")), m.Views[region])
	require.Equal(t, []string{name}, m.Hosts[region])

	revisions, err := table.Revisions(t.Context(), shop, "prod")
	require.NoError(t, err)
	require.Len(t, revisions, 2)
	require.Equal(t, client.Revision{Manifest: m, ID: manifest}, revisions[0], "the newest is the current one")
	require.Equal(t, uint64(1), revisions[1].Manifest.Revision)
	require.Equal(t, map[string]string{"res": "c1"}, revisions[1].Manifest.Builds)
}

func TestWhatTheTableRefusesComesBackAsManifestsOwnError(t *testing.T) {
	c := served(t)
	table := client.New(c.node).Table()
	t.Cleanup(func() { table.Close() })

	_, err := table.Resolve(t.Context(), shop, "staging")
	require.ErrorIs(t, err, client.ErrNotPublished)
	_, _, err = table.Manifest(t.Context(), shop, "staging")
	require.ErrorIs(t, err, client.ErrNotPublished)
	_, err = table.Revisions(t.Context(), shop, "staging")
	require.ErrorIs(t, err, client.ErrNotPublished)
	_, err = table.Object(t.Context(), client.IDOf([]byte("never published")))
	require.ErrorIs(t, err, client.ErrNoObject)
	_, err = table.Environments(t.Context(), "")
	require.ErrorIs(t, err, client.ErrNoProject)

	_, err = table.Publish(t.Context(), revision(3))
	require.NoError(t, err)
	_, err = table.Publish(t.Context(), revision(2))
	require.ErrorIs(t, err, client.ErrStaleRevision)
	_, err = table.Publish(t.Context(), client.Publication{Project: "impostor", Environment: "prod", Revision: 1, Compiled: []byte("x"), Hosts: []string{name}})
	require.ErrorIs(t, err, client.ErrHostClaimed)
}

func TestAManifestsNodeIsReadAtItsOwnAddress(t *testing.T) {
	c := served(t)
	_, err := client.New(c.node).At("")
	require.Error(t, err)

	r, err := client.New(c.node).At(c.at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })

	project, environment, err := r.ResolveHost(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, [2]string{shop, "prod"}, [2]string{project, environment})
	_, _, err = r.ResolveHost(t.Context(), "nobody.example.com")
	require.ErrorIs(t, err, client.ErrNoHost)

	v, err := r.ResolveView(t.Context(), shop, "prod", region)
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte(region+" c1")), v.Object)
	require.Equal(t, uint64(1), v.Revision)
	require.Equal(t, []string{name}, v.Hosts)
	require.Equal(t, map[string]string{"res": "c1"}, v.Builds)
	require.NotEmpty(t, v.Manifest)
	_, err = r.ResolveView(t.Context(), shop, "prod", "region-2")
	require.ErrorIs(t, err, client.ErrNoView)

	assigned, err := r.Assigned(t.Context(), region)
	require.NoError(t, err)
	require.Equal(t, []client.Assignment{{Project: shop, Environment: "prod", View: v}}, assigned)
	_, err = r.Assigned(t.Context(), "")
	require.ErrorIs(t, err, client.ErrNoDestination)
}

func TestAReadersSessionIsOpenedAndReleasedThroughTheClient(t *testing.T) {
	c := served(t)
	r, err := client.New(c.node).At(c.at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })

	s, err := r.Watch(t.Context())
	require.NoError(t, err)
	require.True(t, s.Receive(), "%v", s.Err())
	session := s.Msg().GetReady().GetSession()
	require.NotEmpty(t, session)
	require.NoError(t, r.Forget(t.Context(), session, []uint64{1}))
}

func TestViewsReadWhatTheirRegionHoldsAndKeepIt(t *testing.T) {
	c := served(t)
	v := client.New(c.node).Views(region)
	t.Cleanup(func() { v.Close() })
	require.Eventually(t, func() bool { return v.Live() == 1 }, 10*time.Second, 10*time.Millisecond)

	p, err := v.Resolve(t.Context(), shop, "prod")
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte(region+" c1")), p.Object)
	require.Equal(t, []string{name}, p.Hosts)
	require.Equal(t, map[string]string{"res": "c1"}, p.Builds)

	compiled, err := v.Object(t.Context(), p.Object)
	require.NoError(t, err)
	require.Equal(t, region+" c1", string(compiled))

	project, environment, err := v.ResolveHost(t.Context(), " Shop.Example.COM. ")
	require.NoError(t, err)
	require.Equal(t, [2]string{shop, "prod"}, [2]string{project, environment})

	assigned, err := v.Assigned(t.Context())
	require.NoError(t, err)
	require.Len(t, assigned, 1)
	require.Equal(t, p.Object, assigned[0].View.Object)

	_, _, err = v.ResolveHost(t.Context(), "nobody.example.com")
	require.ErrorIs(t, err, client.ErrNoHost)
	_, err = v.Resolve(t.Context(), shop, "staging")
	require.ErrorIs(t, err, client.ErrNotPublished)

	require.Equal(t, client.Held{Hosts: 2, Views: 2, Assigned: 1}, v.Held(), "an absence is kept as an answer is")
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

	_, _, err := v.ResolveHost(t.Context(), "nobody.example.com")
	require.ErrorIs(t, err, client.ErrNoHost)
	require.Eventually(t, func() bool { return v.Live() == 1 }, 10*time.Second, 10*time.Millisecond)

	to := &told{}
	v.Tell(to)
	p, err := v.Resolve(t.Context(), shop, "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(1), p.Revision)
	before := to.times.Load()

	c.register.Publish(t, revision(2))
	require.Eventually(t, func() bool { return to.times.Load() > before }, 10*time.Second, 10*time.Millisecond)
	p, err = v.Resolve(t.Context(), shop, "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(2), p.Revision, "what it was told of is read again")
}

func TestViewsKeepNoMoreAnswersOfAKindThanTheirLimit(t *testing.T) {
	c := served(t)
	v := client.New(c.node).ViewsWithin(region, protocolcache.CacheLimits{Max: 1, Watched: time.Minute, Unwatched: time.Minute})
	t.Cleanup(func() { v.Close() })
	require.Eventually(t, func() bool { return v.Live() == 1 }, 10*time.Second, 10*time.Millisecond)

	for _, fqdn := range []string{name, "nobody.example.com", "other.example.com"} {
		v.ResolveHost(t.Context(), fqdn)
	}
	require.Equal(t, client.Held{Hosts: 1}, v.Held())
}

func TestViewsOfNoRegionReadTheDefaultRegion(t *testing.T) {
	c := served(t)
	c.register.Publish(t, client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("whole"),
		Views: []client.View{{Destination: schema.DefaultRegion, Compiled: []byte("default")}, {Destination: region, Compiled: []byte("elsewhere")}}})

	v := client.New(c.node).Views("")
	t.Cleanup(func() { v.Close() })
	p, err := v.Resolve(t.Context(), "blog", "prod")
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
