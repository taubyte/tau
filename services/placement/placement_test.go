package placement

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/cm/settings"
)

// A service's report is the advice a reader is given, cached, and dropped once a
// later report changes it.
func TestAReportIsAdvisedAndAChangeIsTold(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, settings.Defaults())
	worker, at := c.outside("worker")
	reader, _ := c.outside("gateway")

	require.Eventually(t, func() bool { return reader.w.Live() == 1 }, 30*time.Second, 20*time.Millisecond, "the reader never held a session")
	require.NoError(t, worker.Update(ctx, "worker", Report{Room: 0.8, Placements: []Placement{{Resource: "api.example.com"}, {Resource: "api.example.com"}}}))
	cs, err := reader.Advise(ctx, "worker", "api.example.com")
	require.NoError(t, err)
	require.Equal(t, []Candidate{{Peer: at.ID(), Holds: true, Room: 0.8}}, cs)
	require.Equal(t, 1, reader.advice.Len(), "the advice was not cached")

	require.NoError(t, worker.Update(ctx, "worker", Report{Room: 0.8}))
	require.Eventually(t, func() bool { return reader.advice.Len() == 0 }, 10*time.Second, 20*time.Millisecond,
		"a report that changed the advice kept it cached")
	cs, err = reader.Advise(ctx, "worker", "api.example.com")
	require.NoError(t, err)
	require.Equal(t, []Candidate{{Peer: at.ID(), Room: 0.8}}, cs, "a node that stopped holding it is any node of the service")
}

// A project's resource is advised only where the manifests place it.
func TestQueryLooksAtTheManifests(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, settings.Defaults())
	worker, at := c.outside("worker")
	require.NoError(t, worker.Update(ctx, "worker", Report{Room: 0.5, Placements: []Placement{{Resource: c.shop.handle()}}}))

	beside := NewClient(servicetest.As(c.nodes[0], "gateway"))
	t.Cleanup(func() { beside.Close() })
	cs, err := beside.Advise(ctx, "worker", c.shop.handle())
	require.NoError(t, err)
	require.Equal(t, []Candidate{{Peer: at.ID(), Holds: true, Room: 0.5}}, cs)

	elsewhere := c.shop
	elsewhere.log = idOf(t, "not deployed")
	cs, err = beside.Advise(ctx, "worker", elsewhere.handle())
	require.NoError(t, err)
	require.Empty(t, cs, "a resource the region's view does not hold was advised")
	unknown := project{id: idOf(t, "nobody's"), log: c.shop.log}
	cs, err = beside.Advise(ctx, "worker", unknown.handle())
	require.NoError(t, err)
	require.Empty(t, cs, "a project never published was advised")

	// A deployment, which is what a worker holds, is advised where it is published.
	require.NoError(t, worker.Update(ctx, "worker", Report{Room: 0.5, Placements: []Placement{{Resource: c.shop.id + "/prod"}}}))
	cs, err = beside.Advise(ctx, "worker", c.shop.id+"/prod")
	require.NoError(t, err)
	require.Equal(t, []Candidate{{Peer: at.ID(), Holds: true, Room: 0.5}}, cs)
	cs, err = beside.Advise(ctx, "worker", unknown.id+"/prod")
	require.NoError(t, err)
	require.Empty(t, cs, "a deployment never published was advised")

	// A node still holding what is not deployed here, as one does between a withdrawal
	// and unloading it, is advised to nobody.
	require.NoError(t, worker.Update(ctx, "worker", Report{Room: 0.5, Placements: []Placement{{Resource: elsewhere.handle()}}}))
	cs, err = beside.Advise(ctx, "worker", elsewhere.handle())
	require.NoError(t, err)
	require.Empty(t, cs, "a resource held but not deployed here was advised")
}

// A region whose settings leave placement's candidates and load zero is placed by
// their defaults: three nodes named, and one carrying while it is not busy.
func TestARegionLeavingPlacementZeroIsPlacedByTheDefaults(t *testing.T) {
	ctx := t.Context()
	region := settings.Defaults()
	region.PlacementCandidates, region.PlacementLoad = 0, 0
	c := newCloud(t, 1, region)
	holder, at := c.outside("worker")
	require.NoError(t, holder.Update(ctx, "worker", Report{Room: 0.9, Handling: 1, Placements: []Placement{{Resource: "api.example.com"}}}))
	for range 3 {
		free, _ := c.outside("worker")
		require.NoError(t, free.Update(ctx, "worker", Report{Room: 0.5}))
	}

	cs, err := holder.Advise(ctx, "worker", "api.example.com")
	require.NoError(t, err)
	require.Len(t, cs, 3, "a region leaving candidates zero was not named three nodes")
	cs, err = holder.Carried(ctx, "worker", "api.example.com")
	require.NoError(t, err)
	require.Equal(t, []Candidate{{Peer: at.ID(), Holds: true, Room: 0.9, Handling: 1}}, cs,
		"a region leaving the load zero had a node handling one thing counted busy")
}

// Provisioning is refused for a resource not deployed in the region and on a node
// with no room, and allowed otherwise.
func TestProvisioningAsksForPermission(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, settings.Defaults())
	worker, _ := c.outside("worker")

	ok, reason, err := worker.Provision(ctx, "worker", c.shop.handle())
	require.NoError(t, err)
	require.True(t, ok, "a node that never reported was refused: %s", reason)

	elsewhere := c.shop
	elsewhere.log = idOf(t, "not deployed")
	ok, reason, err = worker.Provision(ctx, "worker", elsewhere.handle())
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, "not placed in this region", reason)

	require.NoError(t, worker.Update(ctx, "worker", Report{Room: 0}))
	ok, reason, err = worker.Provision(ctx, "worker", c.shop.handle())
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, "no room", reason)

	_, _, err = worker.Provision(ctx, "", "r")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// A report reaching a node that does not lead placement's database is kept by the
// one that does, for the node that sent it.
func TestAReportIsKeptByTheLeader(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 3, settings.Defaults())
	_, at := c.outside("worker")
	follower := c.follower()
	require.NotNil(t, follower)

	conn, err := rpc.NewClient(at.Host(), follower.host.ID(), Protocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	api := placementv1connect.NewPlacementServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	_, err = api.Update(ctx, connect.NewRequest(&placementv1.UpdateRequest{Service: "worker", Room: 0.4, Placements: []*placementv1.Placement{{Resource: "r"}}}))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		seen, ok, err := c.leader().store.sightOf(ctx, at.ID().String(), "worker")
		return err == nil && ok && seen.room == 0.4
	}, 10*time.Second, 20*time.Millisecond, "the leader never kept the report for the node that sent it")

	moving := connect.NewRequest(&placementv1.UpdateRequest{Service: "worker", Room: 0.4})
	moving.Header().Set(forHeader, at.ID().String())
	_, err = api.Update(ctx, moving)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a report passed on twice was chased round the group")
}

// What a request must say, it says, or it is refused as such.
func TestBadRequestsAreRefused(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, settings.Defaults())
	worker, _ := c.outside("worker")
	for _, room := range []float64{-0.1, 1.1} {
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(worker.Update(ctx, "worker", Report{Room: room})))
	}
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(worker.Update(ctx, "", Report{Room: 0.5})))

	h := handler{c.places[0]}
	for _, req := range []*placementv1.AdviseRequest{{Resources: []string{"r"}}, {Service: "worker"}, {Service: "worker", Resources: make([]string, maxResources+1)}} {
		_, err := h.Advise(ctx, connect.NewRequest(req))
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}
	bad := connect.NewRequest(&placementv1.UpdateRequest{Service: "worker", Room: 0.5})
	bad.Header().Set(forHeader, "not a peer")
	_, err := h.Update(ctx, bad)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	badProvision := connect.NewRequest(&placementv1.ProvisionRequest{Service: "worker", Resource: "r"})
	badProvision.Header().Set(forHeader, "not a peer")
	_, err = h.Provision(ctx, badProvision)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// A closed placement answers nothing, and a client with no placement to ask says
// so.
func TestNoPlacementIsAnError(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, settings.Defaults())
	srv := c.places[0]
	require.NoError(t, srv.Close())
	require.NoError(t, srv.Close(), "closing twice")
	h := handler{srv}
	_, err := h.Update(ctx, connect.NewRequest(&placementv1.UpdateRequest{Service: "worker"}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	_, err = h.Advise(ctx, connect.NewRequest(&placementv1.AdviseRequest{Service: "worker", Resources: []string{"r"}}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	_, err = h.Provision(ctx, connect.NewRequest(&placementv1.ProvisionRequest{Service: "worker", Resource: "r"}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))

	alone := NewClient(servicetest.As(servicetest.New(t, c.mn), "worker"))
	t.Cleanup(func() { alone.Close() })
	require.ErrorIs(t, alone.Update(ctx, "worker", Report{Room: 0.5}), ErrNoPlacement)
	_, _, err = alone.Provision(ctx, "worker", "r")
	require.ErrorIs(t, err, ErrNoPlacement)
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err = alone.Advise(ctx, "worker", "r")
	require.Error(t, err)
}

// The garbage collector asks a stale service on its node what it holds and keeps
// that instead of what it last reported.
func TestTheGarbageCollectorChecksPlacementsWithTheService(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, quick())
	worker, at := c.outside("worker")
	held, err := hold(ctx, at, "worker", constant{Placements: []Placement{{Resource: "kept"}}})
	require.NoError(t, err)
	t.Cleanup(func() { held.Close() })
	require.NoError(t, worker.Update(ctx, "worker", Report{Room: 0.5, Placements: []Placement{{Resource: "reported"}}}))

	s := c.leader().store
	require.Eventually(t, func() bool {
		cs, err := s.advise(ctx, "worker", "kept", 3, &protocolcache.Depends{})
		return err == nil && len(cs) == 1 && cs[0].holds
	}, 10*time.Second, 20*time.Millisecond, "the garbage collector never kept what the worker holds")
	cs, err := s.advise(ctx, "worker", "reported", 3, &protocolcache.Depends{})
	require.NoError(t, err)
	require.False(t, cs[0].holds, "what the worker no longer holds is still held")
}

// A node that answers but runs the service no more has it forgotten at once.
func TestAServiceItsNodeNoLongerRunsIsForgotten(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, quick())
	worker, at := c.outside("worker")
	held, err := hold(ctx, at, "gateway", constant{})
	require.NoError(t, err)
	t.Cleanup(func() { held.Close() })
	require.NoError(t, worker.Update(ctx, "worker", Report{Room: 0.5, Placements: []Placement{{Resource: "r"}}}))

	s := c.leader().store
	require.Eventually(t, func() bool {
		_, ok, err := s.sightOf(ctx, at.ID().String(), "worker")
		return err == nil && !ok
	}, 10*time.Second, 20*time.Millisecond, "a service its node no longer runs was kept")
	require.NoError(t, held.Close())
	require.NoError(t, held.Close(), "releasing twice")
}

// A stale service that cannot be reached is forgotten once it has been silent longer
// than the policy keeps it; one still reporting is kept.
func TestAServiceGoneLongEnoughIsForgotten(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, quick())
	gone, goneAt := c.outside("worker")
	alive, aliveAt := c.outside("gateway")
	require.NoError(t, gone.Update(ctx, "worker", Report{Room: 0.5, Placements: []Placement{{Resource: "r"}}}))
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			if err := alive.Update(ctx, "gateway", Report{Room: 0.5, Placements: []Placement{{Resource: "api.example.com"}}}); err != nil && ctx.Err() == nil {
				t.Logf("reporting: %v", err)
			}
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()

	s := c.leader().store
	require.Eventually(t, func() bool {
		_, ok, err := s.sightOf(ctx, goneAt.ID().String(), "worker")
		return err == nil && !ok
	}, 10*time.Second, 20*time.Millisecond, "a worker gone longer than the policy was kept")
	_, ok, err := s.sightOf(ctx, aliveAt.ID().String(), "gateway")
	require.NoError(t, err)
	require.True(t, ok, "a gateway still reporting was forgotten")

	require.NoError(t, gone.Update(ctx, "worker", Report{Room: 0.5}))
	time.Sleep(quick().PlacementGone)
	leader := c.leader()
	at := leader.store.now()
	leader.sweep(ctx)
	st, err := read(ctx, leader.db)
	require.NoError(t, err)
	(&kernel{t: t}).swept(st, at, quick().PlacementGone)
}

func TestASweepIsEveryPositiveTime(t *testing.T) {
	_, err := New(servicetest.As(servicetest.New(t, peertest.Net(t)), Descriptor.Name), withSweep(0))
	require.ErrorContains(t, err, "positive")
}

// A reader that drops an answer releases it on the node it was bound on.
func TestADroppedAnswerIsReleased(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, settings.Defaults())
	reader, _ := c.outside("gateway")
	require.Eventually(t, func() bool { return reader.w.Live() == 1 }, 30*time.Second, 20*time.Millisecond, "the reader never held a session")
	_, err := reader.Advise(ctx, "worker", "api.example.com")
	require.NoError(t, err)
	require.Equal(t, 1, reader.advice.Len())
	reader.advice.Forget(adviceRead{service: "worker", resource: "api.example.com"})
	require.Equal(t, 0, reader.advice.Len())
	require.Eventually(t, func() bool { return !c.places[0].watches.Watching(placementKey("worker", "api.example.com")) },
		10*time.Second, 20*time.Millisecond, "the answer a reader dropped is still bound")
	res, err := handler{c.places[0]}.Forget(ctx, connect.NewRequest(&protocolcachev1.ForgetRequest{Session: "gone", Entries: []uint64{1}}))
	require.NoError(t, err)
	require.NotNil(t, res.Msg)
}

// An answer is about the one resource asked, naming peers; anything else is an
// error, not advice.
func TestAnAnswerMustBeAboutTheResourceAsked(t *testing.T) {
	_, err := adviceOf(&placementv1.AdviseResponse{})
	require.Error(t, err)
	_, err = adviceOf(&placementv1.AdviseResponse{Advice: []*placementv1.Advice{{}, {}}})
	require.Error(t, err)
	_, err = adviceOf(&placementv1.AdviseResponse{Advice: []*placementv1.Advice{{Candidates: []*placementv1.Candidate{{Peer: "not a peer"}}}}})
	require.Error(t, err)
}

// A sweep over a database that cannot be read stops, and a stale service that
// cannot be checked is left for the next one.
func TestASweepThatCannotReadStops(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, quick())
	srv := c.places[0]
	worker, at := c.outside("worker")
	require.NoError(t, worker.Update(ctx, "worker", Report{Room: 0.5}))
	require.NoError(t, srv.check(ctx, heard{peer: "not a peer", service: "worker", at: time.Now()}, time.Now(), srv.policy(ctx)),
		"a node whose id cannot be read is not gone until the policy says")
	require.NoError(t, srv.db.Close())
	srv.sweep(ctx)
	require.Error(t, srv.check(ctx, heard{peer: at.ID().String(), service: "worker", at: time.Unix(0, 0)}, time.Now(), srv.policy(ctx)))
	// Its database closed under it, the node answers nothing more; closed, the kernel
	// asks it nothing.
	srv.Close()
}

// Placement beside a reader answers it directly; closed, it says so.
func TestPlacementBesideAReaderIsAskedDirectly(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, settings.Defaults())
	beside := NewClient(servicetest.As(c.nodes[0], "worker"))
	t.Cleanup(func() { beside.Close() })
	require.NoError(t, beside.Update(ctx, "worker", Report{Room: 0.5, Placements: []Placement{{Resource: "r"}}}))
	cs, err := beside.Advise(ctx, "worker", "r")
	require.NoError(t, err)
	require.Equal(t, []Candidate{{Peer: c.nodes[0].ID(), Holds: true, Room: 0.5}}, cs, "a report made beside placement is the node's own")
	require.NoError(t, c.places[0].Close())
	// Asked of a resource it never cached: "r"'s answer is the reader's until its
	// session is seen to end, or for a moment when none watched it.
	_, err = beside.Advise(ctx, "worker", "s")
	require.Error(t, err)
}

// constant reports the same thing each time it is asked.
type constant Report

func (c constant) Report() Report { return Report(c) }

// starting is what a test's service reports, which it changes as a running one would
// once it starts what it was granted.
type starting struct {
	mu sync.Mutex
	r  Report
}

func (h *starting) Report() Report {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.r
}

func (h *starting) hold(resource string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.r.Placements = append(h.r.Placements, Placement{Resource: resource})
}

// reporting has cl report what r says for service on a short interval, as a running
// service does, until the test ends.
func reporting(t *testing.T, cl *Client, service string, r Reports) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cl.Reporting(ctx, service, 50*time.Millisecond, r)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
}

// A service reporting reports at once and then on its interval, until it stops.
func TestReportingReportsUntilItStops(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, settings.Defaults())
	worker, at := c.outside("proxy")
	reporting, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Reporting(reporting, "proxy", 20*time.Millisecond, constant{
			Room: 0.5, Handling: 7, Addresses: []string{"203.0.113.7"},
			Placements: []Placement{{Resource: "db.shop.example.com", Port: 40001, Protocol: "postgres", Transport: "tcp"}},
		})
	}()
	s := c.leader().store
	require.Eventually(t, func() bool {
		seen, ok, err := s.sightOf(ctx, at.ID().String(), "proxy")
		return err == nil && ok && seen.handling == 7
	}, 10*time.Second, 20*time.Millisecond, "the report never arrived")
	cs, err := worker.Advise(ctx, "proxy", "db.shop.example.com")
	require.NoError(t, err)
	require.Equal(t, []Candidate{{Peer: at.ID(), Holds: true, Room: 0.5, Handling: 7, Addresses: []string{"203.0.113.7"}, Port: 40001, Protocol: "postgres", Transport: "tcp"}}, cs)
	stop()
	<-done

	alone := NewClient(servicetest.As(servicetest.New(t, c.mn), "proxy"))
	t.Cleanup(func() { alone.Close() })
	ended, end := context.WithCancel(ctx)
	end()
	alone.Reporting(ended, "proxy", time.Hour, constant{})
}

// Of the proxies listening for a name, clients are sent to the least busy, and to
// more of them only once every one in use is past the region's load: what dns
// answers with (D9).
func TestClientsGoToTheNextProxyOnceOneIsBusy(t *testing.T) {
	ctx := t.Context()
	region := settings.Defaults()
	region.PlacementLoad = 10
	c := newCloud(t, 1, region)
	first, firstAt := c.outside("proxy")
	second, secondAt := c.outside("proxy")
	socket := func(port int) []Placement {
		return []Placement{{Resource: "db.example.com", Port: port, Protocol: "postgres", Transport: "tcp"}}
	}
	require.NoError(t, first.Update(ctx, "proxy", Report{Room: 0.9, Handling: 1, Placements: socket(40001)}))
	require.NoError(t, second.Update(ctx, "proxy", Report{Room: 0.9, Handling: 2, Placements: socket(40002)}))

	used := func() []libp2ppeer.ID {
		cs, err := second.Carried(ctx, "proxy", "db.example.com")
		require.NoError(t, err)
		var out []libp2ppeer.ID
		for _, cand := range cs {
			out = append(out, cand.Peer)
		}
		return out
	}
	require.Eventually(t, func() bool { return slices.Equal(used(), []libp2ppeer.ID{firstAt.ID()}) }, 10*time.Second, 20*time.Millisecond,
		"clients were not sent to the least busy proxy alone")

	require.NoError(t, first.Update(ctx, "proxy", Report{Room: 0.9, Handling: 50, Placements: socket(40001)}))
	require.Eventually(t, func() bool { return slices.Equal(used(), []libp2ppeer.ID{secondAt.ID()}) }, 10*time.Second, 20*time.Millisecond,
		"clients kept going to the busy proxy")

	require.NoError(t, second.Update(ctx, "proxy", Report{Room: 0.9, Handling: 60, Placements: socket(40002)}))
	require.Eventually(t, func() bool { return len(used()) == 2 }, 10*time.Second, 20*time.Millisecond,
		"both busy, clients were not sent to both")
}

// A service is held between its scale's bounds: its floor is carried before any
// request, and its ceiling is counted on the leader, where a grant is written in the
// commit that counted the others, so two nodes asking at once cannot both pass it.
func TestAServiceIsCarriedWithinItsScale(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 3, settings.Defaults())
	const project, whoami = "e46d8c9a-2003-8865-8cf1-2914b7621060", "3f6675a4-aec5-80fa-ac31-a2f916f384f8"
	c.publish(project, corpus(t, project, "with/service"), scales{
		"089306f1-2ae6-807d-9324-e9f01fd2a8a1": {least: 1},
		"6c30eb10-4634-8310-8e9c-8870a6c02bc2": {least: 1},
		"9ed83b3f-ee41-4d6d-94c7-1e63394a294c": {least: 1},
		"2860b5e9-9323-8e6b-b892-a2aa5fcf1704": {least: 1},
		whoami:                                 {least: 1, most: 1},
	})
	handle := specs.Handle(project, "prod", whoami)

	// THE WORKERS KEEP REPORTING, as running ones do, and the first reports what it was
	// granted once it starts it.
	first, firstAt := c.outside("worker")
	second, secondAt := c.outside("worker")
	firstHolds := &starting{r: Report{Room: 0.9}}
	reporting(t, first, "worker", firstHolds)
	reporting(t, second, "worker", constant{Room: 0.5})

	carrying := func(cl *Client, self libp2ppeer.ID) bool {
		ok, err := cl.Carrying(ctx, "worker", handle, self)
		require.NoError(t, err)
		return ok
	}
	require.Eventually(t, func() bool { return carrying(first, firstAt.ID()) }, 10*time.Second, 20*time.Millisecond,
		"a service with a floor of one was carried by nobody")
	// A READER SEEING NO NODE YET CARRIES, as when placement cannot be asked; once it
	// sees both, one does.
	require.Eventually(t, func() bool { return !carrying(second, secondAt.ID()) }, 10*time.Second, 20*time.Millisecond,
		"a service at most one was carried twice")
	require.True(t, carrying(first, firstAt.ID()))

	ok, _, err := first.Provision(ctx, "worker", handle)
	require.NoError(t, err)
	require.True(t, ok)
	firstHolds.hold(handle)

	// Asked through a follower, before any report says the first holds it.
	conn, err := rpc.NewClient(secondAt.Host(), c.follower().host.ID(), Protocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	res, err := placementv1connect.NewPlacementServiceClient(conn.HTTP(), conn.URL(), codec.Option()).
		Provision(ctx, connect.NewRequest(&placementv1.ProvisionRequest{Service: "worker", Resource: handle}))
	require.NoError(t, err)
	require.False(t, res.Msg.GetAllowed(), "a second instance was granted past the ceiling")
	require.Equal(t, "already at its most instances, 1", res.Msg.GetReason())

	ok, _, err = first.Provision(ctx, "worker", handle)
	require.NoError(t, err)
	require.True(t, ok, "the node granted it was refused it again")
}
