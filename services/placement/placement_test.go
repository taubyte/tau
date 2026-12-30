package placement

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1/placementv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/placement/client"
)

// A service's report is the advice a reader is given, cached, and dropped once a
// later report changes it.
func TestAReportIsAdvisedAndAChangeIsTold(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, cm.Defaults())
	worker, at := c.outside()
	reader, readerAt := c.outside()

	// The advice is cached on the reader's session, which ends when the network breaks
	// it, so whether it was cached is read of a run the network carried whole between
	// the reader and placement, and the run is made again until one was.
	for {
		require.Eventually(t, func() bool { return reader.Live() == 1 }, 30*time.Second, 20*time.Millisecond, "the reader never held a session")
		faulted := c.mn.Faulted(readerAt.ID(), c.nodes[0].ID())
		require.NoError(t, worker.Update(ctx, "worker", client.Report{Room: 0.8, Placements: []client.Placement{{Resource: "api.example.com"}, {Resource: "api.example.com"}}}))
		cs, err := reader.Advise(ctx, "worker", "api.example.com")
		require.NoError(t, err)
		require.Equal(t, []client.Candidate{{Peer: at.ID(), Holds: true, Room: 0.8}}, cs)
		kept := reader.Kept()

		require.NoError(t, worker.Update(ctx, "worker", client.Report{Room: 0.8}))
		require.Eventually(t, func() bool { return reader.Kept() == 0 }, 10*time.Second, 20*time.Millisecond,
			"a report that changed the advice kept it cached")
		cs, err = reader.Advise(ctx, "worker", "api.example.com")
		require.NoError(t, err)
		require.Equal(t, []client.Candidate{{Peer: at.ID(), Room: 0.8}}, cs, "a node that stopped holding it is any node of the service")
		if c.mn.Faulted(readerAt.ID(), c.nodes[0].ID()) == faulted {
			require.Equal(t, 1, kept, "the advice was not cached")
			return
		}
		reader.Drop("worker", "api.example.com")
	}
}

// A project's resource is advised only where the manifests place it.
func TestQueryLooksAtTheManifests(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, cm.Defaults())
	worker, at := c.outside()
	require.NoError(t, worker.Update(ctx, "worker", client.Report{Room: 0.5, Placements: []client.Placement{{Resource: c.shop.handle()}}}))

	beside := client.New(c.nodes[0].Node)
	t.Cleanup(func() { beside.Close() })
	cs, err := beside.Advise(ctx, "worker", c.shop.handle())
	require.NoError(t, err)
	require.Equal(t, []client.Candidate{{Peer: at.ID(), Holds: true, Room: 0.5}}, cs)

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
	require.NoError(t, worker.Update(ctx, "worker", client.Report{Room: 0.5, Placements: []client.Placement{{Resource: c.shop.id + "/prod"}}}))
	cs, err = beside.Advise(ctx, "worker", c.shop.id+"/prod")
	require.NoError(t, err)
	require.Equal(t, []client.Candidate{{Peer: at.ID(), Holds: true, Room: 0.5}}, cs)
	cs, err = beside.Advise(ctx, "worker", unknown.id+"/prod")
	require.NoError(t, err)
	require.Empty(t, cs, "a deployment never published was advised")

	// A node still holding what is not deployed here, as one does between a withdrawal
	// and unloading it, is advised to nobody.
	require.NoError(t, worker.Update(ctx, "worker", client.Report{Room: 0.5, Placements: []client.Placement{{Resource: elsewhere.handle()}}}))
	cs, err = beside.Advise(ctx, "worker", elsewhere.handle())
	require.NoError(t, err)
	require.Empty(t, cs, "a resource held but not deployed here was advised")
}

// A region whose settings leave placement's candidates and load zero is placed by
// their defaults: three nodes named, and one carrying while it is not busy.
func TestARegionLeavingPlacementZeroIsPlacedByTheDefaults(t *testing.T) {
	ctx := t.Context()
	region := cm.Defaults()
	region.PlacementCandidates, region.PlacementLoad = 0, 0
	c := newCloud(t, 1, region)
	holder, at := c.outside()
	require.NoError(t, holder.Update(ctx, "worker", client.Report{Room: 0.9, Handling: 1, Placements: []client.Placement{{Resource: "api.example.com"}}}))
	for range 3 {
		free, _ := c.outside()
		require.NoError(t, free.Update(ctx, "worker", client.Report{Room: 0.5}))
	}

	cs, err := holder.Advise(ctx, "worker", "api.example.com")
	require.NoError(t, err)
	require.Len(t, cs, 3, "a region leaving candidates zero was not named three nodes")
	cs, err = holder.Carried(ctx, "worker", "api.example.com")
	require.NoError(t, err)
	require.Equal(t, []client.Candidate{{Peer: at.ID(), Holds: true, Room: 0.9, Handling: 1}}, cs,
		"a region leaving the load zero had a node handling one thing counted busy")
}

// Provisioning is refused for a resource not deployed in the region and on a node
// with no room, and allowed otherwise.
func TestProvisioningAsksForPermission(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, cm.Defaults())
	worker, _ := c.outside()

	ok, reason, err := worker.Provision(ctx, "worker", c.shop.handle())
	require.NoError(t, err)
	require.True(t, ok, "a node that never reported was refused: %s", reason)

	elsewhere := c.shop
	elsewhere.log = idOf(t, "not deployed")
	ok, reason, err = worker.Provision(ctx, "worker", elsewhere.handle())
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, "not placed in this region", reason)

	require.NoError(t, worker.Update(ctx, "worker", client.Report{Room: 0}))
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
	c := newCloud(t, 3, cm.Defaults())
	_, at := c.outside()
	update := func(i int, req *connect.Request[placementv1.UpdateRequest]) error {
		conn, err := rpc.NewClient(at.Host(), c.places[i].host.ID(), client.Protocol)
		if err != nil {
			return err
		}
		defer conn.Close()
		_, err = placementv1connect.NewPlacementServiceClient(conn.HTTP(), conn.URL(), codec.Option()).Update(ctx, req)
		return err
	}

	require.NoError(t, rpctest.Sent(t, func() error {
		return c.throughFollower(at, func(i int) error {
			return update(i, connect.NewRequest(&placementv1.UpdateRequest{Service: "worker", Room: 0.4, Placements: []*placementv1.Placement{{Resource: "r"}}}))
		})
	}))
	require.Eventually(t, func() bool {
		leader := c.leader()
		if leader == nil {
			return false
		}
		seen, ok, err := leader.store.sightOf(ctx, at.ID().String(), "worker")
		return err == nil && ok && seen.room == 0.4
	}, 10*time.Second, 20*time.Millisecond, "the leader never kept the report for the node that sent it")

	// Unavailable is also what a call the network broke answers, so the refusal is read
	// of a call the network carried whole.
	for {
		var faulted bool
		err := c.onFollower(at, func(i int) error {
			p := c.places[i].host.ID()
			before := c.mn.Faulted(at.ID(), p)
			err := update(i, sentFor(&placementv1.UpdateRequest{Service: "worker", Room: 0.4}, at.ID()))
			faulted = c.mn.Faulted(at.ID(), p) != before
			return err
		})
		if !faulted {
			require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a report passed on twice was chased round the group: %v", err)
			return
		}
		require.True(t, rpctest.SendAgain(err), "a report passed on twice the network broke answered %v", err)
	}
}

// What a request must say, it says, or it is refused as such.
func TestBadRequestsAreRefused(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, cm.Defaults())
	worker, _ := c.outside()
	for _, room := range []float64{-0.1, 1.1} {
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(worker.Update(ctx, "worker", client.Report{Room: room})))
	}
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(worker.Update(ctx, "", client.Report{Room: 0.5})))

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
	c := newCloud(t, 1, cm.Defaults())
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

	alone := client.New(servicetest.New(t, c.mn).Node)
	t.Cleanup(func() { alone.Close() })
	require.ErrorIs(t, alone.Update(ctx, "worker", client.Report{Room: 0.5}), client.ErrUnreachable)
	_, _, err = alone.Provision(ctx, "worker", "r")
	require.ErrorIs(t, err, client.ErrUnreachable)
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
	s := c.leader().store
	// A node the network keeps from the collector longer than the policy allows is
	// forgotten rather than asked, so the check is made again with a new node holding
	// resources of its own until one ran with the network between them whole.
	for run := 0; ; run++ {
		kept, reported := fmt.Sprintf("kept%d", run), fmt.Sprintf("reported%d", run)
		worker, at := c.outside()
		held, err := client.Hold(ctx, at, "worker", constant{Placements: []client.Placement{{Resource: kept}}})
		require.NoError(t, err)
		t.Cleanup(func() { held.Close() })
		faulted := c.mn.Faulted(at.ID(), c.nodes[0].ID())
		require.NoError(t, worker.Update(ctx, "worker", client.Report{Room: 0.5, Placements: []client.Placement{{Resource: reported}}}))

		var holds bool
		require.Eventually(t, func() bool {
			cs, err := s.advise(ctx, "worker", kept, 3, quiet, &protocolcache.Depends{})
			holds = err == nil && len(cs) > 0 && cs[0].peer == at.ID().String() && cs[0].holds
			return holds || c.mn.Faulted(at.ID(), c.nodes[0].ID()) != faulted
		}, 10*time.Second, 20*time.Millisecond, "the garbage collector never kept what the worker holds")
		if holds {
			require.Empty(t, holdersIn(ctx, t, s, "worker", reported), "what the worker no longer holds is still held")
			return
		}
	}
}

// A node that answers but runs the service no more has it forgotten at once.
func TestAServiceItsNodeNoLongerRunsIsForgotten(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, quick())
	worker, at := c.outside()
	held, err := client.Hold(ctx, at, "gateway", constant{})
	require.NoError(t, err)
	t.Cleanup(func() { held.Close() })
	require.NoError(t, worker.Update(ctx, "worker", client.Report{Room: 0.5, Placements: []client.Placement{{Resource: "r"}}}))

	s := c.leader().store
	require.Eventually(t, func() bool {
		_, ok, err := s.sightOf(ctx, at.ID().String(), "worker")
		return err == nil && !ok
	}, 10*time.Second, 20*time.Millisecond, "a service its node no longer runs was kept")
	require.NoError(t, held.Close())
	require.NoError(t, held.Close(), "releasing twice")
}

// releasing is a node's service that lets a resource go when placement's collector
// asks, keeping what it was asked to release.
type releasing struct {
	starting
	asked []string
}

func (r *releasing) Release(_ context.Context, resource string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, resource)
	r.r.Placements = slices.DeleteFunc(r.r.Placements, func(p client.Placement) bool { return p.Resource == resource })
	return nil
}

func (r *releasing) released() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.asked)
}

// The collector has the nodes holding a stateless service, one mounting nothing, past
// its most let it go: the ones advise ranks last, whichever order they reported in,
// the one ranked first keeping it. A service mounting a volume is stateful, and held
// past its most is never released, and neither is a stateless one within it.
func TestTheCollectorReleasesAStatelessServicePastItsMost(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, cm.Defaults())
	const stateless, whoamiStateless = "b0b85b50-2ac1-4b91-9bb3-5f8b3a79a310", "3749a3c8-5d14-4aad-821c-89cebd29a53f"
	c.publish(stateless, corpus(t, stateless, "with/stateless"), scales{
		"22059088-24ac-486a-a7d0-97d5ffdfe2a3": {least: 1},
		"21248c9a-b1ed-4f7a-a8f9-4581e2376471": {least: 1},
		"58c91b37-ab51-4cb9-8202-c77aacfad1ad": {least: 1},
		"170eb843-e7cd-4a2f-94ad-2155f31316b5": {least: 1},
		whoamiStateless:                        {most: 1},
	})
	stateful, whoamiStateful := publishMounting(c)
	surplus, kept := specs.Handle(stateless, "prod", whoamiStateless), specs.Handle(stateful, "prod", whoamiStateful)

	s := c.leader().store
	holding := func(resource string) []string {
		cs, err := s.advise(ctx, "worker", resource, 10, quiet, &protocolcache.Depends{})
		require.NoError(t, err)
		var out []string
		for _, c := range cs {
			if c.holds {
				out = append(out, c.peer)
			}
		}
		return out
	}

	// THE FIRST TO REPORT IS RANKED LAST, so a node that held the service alone is the
	// one released once a roomier node holds it too.
	var nodes []*releasing
	var peers []string
	for _, room := range []float64{0.5, 0.7, 0.9} {
		cl, at := c.outside()
		r := &releasing{starting: starting{r: client.Report{Room: room, Placements: []client.Placement{{Resource: surplus}, {Resource: kept}}}}}
		held, err := client.Hold(ctx, at, "worker", r)
		require.NoError(t, err)
		t.Cleanup(func() { held.Close() })
		require.NoError(t, cl.Update(ctx, "worker", r.Report()))
		nodes, peers = append(nodes, r), append(peers, at.ID().String())
		if len(nodes) == 1 {
			require.Eventually(t, func() bool { return slices.Equal(holding(surplus), peers) }, 10*time.Second, 20*time.Millisecond)
			c.leader().trim(ctx, c.leader().policy(ctx))
			require.Equal(t, []string{peers[0]}, holding(surplus), "a stateless service within its most was released")
			require.Empty(t, r.released())
		}
	}

	require.Eventually(t, func() bool { return slices.Equal(holding(surplus), peers[2:]) }, 10*time.Second, 20*time.Millisecond,
		"the stateless service past its most was never released from the nodes ranked last")
	require.Empty(t, nodes[2].released(), "the node ranked first was asked to release")
	for _, r := range nodes[:2] {
		require.Equal(t, []string{surplus}, slices.Compact(r.released()), "a node released something other than the surplus")
	}
	require.ElementsMatch(t, peers, holding(kept), "a stateful service was released")
}

// A release the collector cannot make is said, and leaves what placement holds: a
// peer it cannot name, a node whose service cannot be reached, and one that keeps
// what it holds, whether asked directly or by a sweep finding it past the most.
func TestAReleaseThatCannotBeMadeIsSaid(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, cm.Defaults())
	const project, whoami = "b0b85b50-2ac1-4b91-9bb3-5f8b3a79a310", "3749a3c8-5d14-4aad-821c-89cebd29a53f"
	c.publish(project, corpus(t, project, "with/stateless"), scales{
		"22059088-24ac-486a-a7d0-97d5ffdfe2a3": {least: 1},
		"21248c9a-b1ed-4f7a-a8f9-4581e2376471": {least: 1},
		"58c91b37-ab51-4cb9-8202-c77aacfad1ad": {least: 1},
		"170eb843-e7cd-4a2f-94ad-2155f31316b5": {least: 1},
		whoami:                                 {most: 1},
	})
	surplus := specs.Handle(project, "prod", whoami)
	srv := c.leader()
	pol := srv.policy(ctx)

	require.Error(t, srv.release(ctx, "not a peer", "worker", surplus, pol))
	_, silent := c.outside()
	require.Error(t, srv.release(ctx, silent.ID().String(), "worker", surplus, pol), "a node serving nothing released")

	first, _ := c.outside()
	require.NoError(t, first.Update(ctx, "worker", client.Report{Room: 0.9, Placements: []client.Placement{{Resource: surplus}}}))
	worker, at := c.outside()
	kept := keeping{resource: surplus}
	held, err := client.Hold(ctx, at, "worker", kept)
	require.NoError(t, err)
	t.Cleanup(func() { held.Close() })
	require.NoError(t, worker.Update(ctx, "worker", kept.Report()))
	holding := func() int {
		cs, err := srv.store.advise(ctx, "worker", surplus, 3, pol, &protocolcache.Depends{})
		require.NoError(t, err)
		n := 0
		for _, c := range cs {
			if c.holds {
				n++
			}
		}
		return n
	}
	require.Eventually(t, func() bool { return holding() == 2 }, 10*time.Second, 20*time.Millisecond)

	err = rpctest.Sent(t, func() error { return srv.release(ctx, at.ID().String(), "worker", surplus, pol) })
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "the collector was not told the node keeps it: %v", err)
	srv.trim(ctx, pol)
	require.Equal(t, 2, holding(), "a release refused forgot what the node holds")
}

// keeping is a node's service holding resource, which it keeps whatever the count.
type keeping struct{ resource string }

func (k keeping) Report() client.Report {
	return client.Report{Room: 0.5, Placements: []client.Placement{{Resource: k.resource}}}
}

func (keeping) Release(_ context.Context, resource string) error {
	return fmt.Errorf("%w: %s", client.ErrKept, resource)
}

// statelessDeployment is the with/stateless corpus project published in a cloud's
// region, and the handle of its service, which runs on at most one node.
type statelessDeployment struct {
	project  string
	compiled []byte
	service  string
}

func deployStateless(c *cloud) statelessDeployment {
	c.t.Helper()
	const project, whoami = "b0b85b50-2ac1-4b91-9bb3-5f8b3a79a310", "3749a3c8-5d14-4aad-821c-89cebd29a53f"
	d := statelessDeployment{project: project, compiled: corpus(c.t, project, "with/stateless"), service: specs.Handle(project, "prod", whoami)}
	c.publish(project, d.compiled, scales{
		"22059088-24ac-486a-a7d0-97d5ffdfe2a3": {least: 1},
		"21248c9a-b1ed-4f7a-a8f9-4581e2376471": {least: 1},
		"58c91b37-ab51-4cb9-8202-c77aacfad1ad": {least: 1},
		"170eb843-e7cd-4a2f-94ad-2155f31316b5": {least: 1},
		whoami:                                 {most: 1},
	})
	return d
}

// publishMounting publishes the with/volume corpus project in a cloud's region: its
// service mounts a volume, which makes it stateful, and runs on at most one node. It
// answers the project's id and the service's.
func publishMounting(c *cloud) (project, service string) {
	c.t.Helper()
	const volume, whoami = "a4a0170e-180b-4b15-ba44-baec1ccbb5dd", "3834b7d8-6411-44b5-9eea-ed2631d33cf8"
	c.publish(volume, corpus(c.t, volume, "with/volume"), scales{
		"566a1ee8-0385-4384-ae52-ac641b79dfee": {least: 1},
		"92a0a2fb-edf7-4689-ace1-9a8f060d7a5c": {least: 1},
		"98e91dca-bedd-4203-abf9-d63bb89a58ee": {least: 1},
		"613d3be8-19e4-4f50-bf27-3b78d5d84181": {least: 1},
		"66b6c846-5004-4b2e-98b4-ddf2850f744d": {least: 1},
		whoami:                                 {least: 1, most: 1},
	})
	return volume, whoami
}

// holding is a node running service as r says, which reported it once and answers
// placement's collector: its peer id.
func (c *cloud) holding(service string, r client.Reports) string {
	c.t.Helper()
	cl, at := c.outside()
	held, err := client.Hold(c.t.Context(), at, service, r)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { held.Close() })
	require.NoError(c.t, cl.Update(c.t.Context(), service, r.Report()))
	return at.ID().String()
}

// holdersIn is every node placement's store holds resource of service on.
func holdersIn(ctx context.Context, t require.TestingT, s *store, service, resource string) []string {
	cs, err := s.advise(ctx, service, resource, 10, quiet, &protocolcache.Depends{})
	require.NoError(t, err)
	return holdersOf(cs)
}

// holdingOne is a report of room, holding resource alone.
func holdingOne(room float64, resource string) client.Report {
	return client.Report{Room: room, Placements: []client.Placement{{Resource: resource}}}
}

func releasingAt(room float64, resource string) *releasing {
	return &releasing{starting: starting{r: holdingOne(room, resource)}}
}

// errBusy is a release a node's service could not make this time.
var errBusy = errors.New("busy starting another instance")

// faltering is a node's service whose first releases fail, as a busy one's do, and
// which lets the resource go once they are spent.
type faltering struct {
	releasing
	failing int
}

func (f *faltering) Release(ctx context.Context, resource string) error {
	if f.fails(resource) {
		return errBusy
	}
	return f.releasing.Release(ctx, resource)
}

// fails is whether this release fails, kept as asked when it does.
func (f *faltering) fails(resource string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failing == 0 {
		return false
	}
	f.failing--
	f.asked = append(f.asked, resource)
	return true
}

// A release that fails part-way through a sweep leaves that node holding the
// resource, and the rest of the sweep is still asked; the next sweep asks that node
// again, and once every node past the most let it go, no sweep asks again.
func TestAReleaseThatFailsIsAskedAgainOnTheNextSweep(t *testing.T) {
	c := newCloud(t, 1, cm.Defaults(), withSweep(time.Hour))
	d := deployStateless(c)
	srv := c.leader()
	// What each sweep asked is counted of sweeps whose asks the network carried whole: a
	// run with a sweep it faulted is checked for what a sweep promises then, its nodes
	// are forgotten, and the run is made again on new ones.
	for !releasesFailedAreAskedAgain(t, c, srv, d) {
	}
}

// releasesFailedAreAskedAgain sweeps three nodes holding d's service, the busy one
// failing its first release, and says whether every sweep was carried whole.
func releasesFailedAreAskedAgain(t *testing.T, c *cloud, srv *server, d statelessDeployment) bool {
	t.Helper()
	ctx := t.Context()
	kept, idle := releasingAt(0.9, d.service), releasingAt(0.5, d.service)
	busy := &faltering{releasing: releasing{starting: starting{r: holdingOne(0.7, d.service)}}, failing: 1}
	first, second, third := c.holding("worker", kept), c.holding("worker", busy), c.holding("worker", idle)
	holdsOn := func(peers ...string) func(*assert.CollectT) {
		return func(ct *assert.CollectT) {
			require.ElementsMatch(ct, peers, holdersIn(ctx, ct, srv.store, "worker", d.service))
		}
	}
	require.EventuallyWithT(t, holdsOn(first, second, third), 10*time.Second, 20*time.Millisecond)

	faults := func() uint64 {
		var n uint64
		for _, p := range []string{first, second, third} {
			id, err := libp2ppeer.Decode(p)
			require.NoError(t, err)
			n += c.mn.Faulted(srv.host.ID(), id)
		}
		return n
	}
	// sweep is one sweep, and whether the network carried every ask it made whole.
	// One it faulted asked the first node nothing, and each other at most once.
	sweep := func() bool {
		before, faulted := [2]int{len(busy.released()), len(idle.released())}, faults()
		srv.sweep(ctx)
		if faults() == faulted {
			return true
		}
		require.Empty(t, kept.released(), "the node ranked first was asked to release")
		require.LessOrEqual(t, len(busy.released()), before[0]+1, "a sweep asked a node twice")
		require.LessOrEqual(t, len(idle.released()), before[1]+1, "a sweep asked a node twice")
		for _, p := range []string{first, second, third} {
			require.NoError(t, srv.store.forget(ctx, p, "worker"))
		}
		return false
	}

	// RANKED BEFORE THE IDLE NODE, the busy one is asked first: its failure does not
	// end the sweep.
	if !sweep() {
		return false
	}
	require.Equal(t, []string{d.service}, busy.released(), "the busy node was not asked")
	require.Equal(t, []string{d.service}, idle.released(), "a release that failed ended the sweep")
	require.EventuallyWithT(t, holdsOn(first, second), 10*time.Second, 20*time.Millisecond,
		"a release that failed forgot what its node holds, or one made was not kept")

	if !sweep() {
		return false
	}
	require.Equal(t, []string{d.service, d.service}, busy.released(), "the node whose release failed was not asked again")
	require.EventuallyWithT(t, holdsOn(first), 10*time.Second, 20*time.Millisecond, "the release asked again was not kept")

	if !sweep() {
		return false
	}
	require.Len(t, busy.released(), 2, "a node that let it go was asked again")
	require.Len(t, idle.released(), 1, "a node that let it go was asked again")
	require.Empty(t, kept.released(), "the node ranked first was asked to release")
	return true
}

// A stateless service whose deployment left the region is not the collector's to
// release, however many nodes still hold it: its most is no longer this region's.
func TestAServiceNoLongerDeployedHereIsNotReleased(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, cm.Defaults(), withSweep(time.Hour))
	d := deployStateless(c)
	c.withdraw(d.project, 2, d.compiled)
	srv := c.leader()
	require.Eventually(t, func() bool {
		ok, _, _, err := srv.allowed(ctx, d.service)
		return err == nil && !ok
	}, settle, 20*time.Millisecond, "placement never read that the deployment left the region")
	first, second := releasingAt(0.9, d.service), releasingAt(0.5, d.service)
	peers := []string{c.holding("worker", first), c.holding("worker", second)}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.ElementsMatch(ct, peers, holdersIn(ctx, ct, srv.store, "worker", d.service))
	}, 10*time.Second, 20*time.Millisecond)

	srv.sweep(ctx)
	require.Empty(t, first.released())
	require.Empty(t, second.released(), "a service deployed elsewhere was released past a most this region does not hold")
	require.ElementsMatch(t, peers, holdersIn(ctx, t, srv.store, "worker", d.service))
}

// Placement whose database cannot be read releases nothing and answers Unavailable,
// never an empty answer: a trim asks no node to let anything go, a release a node
// made is said when its answer cannot be kept, and advice, grants and listeners are
// refused. Closed, it says so.
func TestPlacementThatCannotReadReleasesNothing(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, cm.Defaults(), withSweep(time.Hour))
	d := deployStateless(c)
	const proxied = "5b2f0c1e-8a4d-4f6b-9c3e-2d7a1b8e4f60"
	c.place(proxied, 1, corpus(t, proxied, "with/proxy/raw"), scales{
		"6042a9d3-158c-4c7b-b755-596d201fd3d0": {least: 1},
		"7a31792b-97f2-4aaf-8439-0d3f1ba48c9a": {least: 1},
		"b3189863-5e79-4425-8464-a8b059d9cf74": {least: 1},
		"6f7ee141-7543-4b04-a324-edfd22b43e07": {least: 1, most: 1},
	})
	srv := c.leader()
	pol := srv.policy(ctx)
	first, second := releasingAt(0.9, d.service), releasingAt(0.5, d.service)
	c.holding("worker", first)
	past := c.holding("worker", second)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.Len(ct, holdersIn(ctx, ct, srv.store, "worker", d.service), 2)
		ls, err := srv.proxies(ctx)
		require.NoError(ct, err)
		require.NotEmpty(ct, ls)
	}, settle, 20*time.Millisecond, "placement never held the service on both nodes, or never read the region's proxy")

	require.NoError(t, srv.db.Close())
	srv.trim(ctx, pol)
	require.Empty(t, first.released())
	require.Empty(t, second.released(), "a trim that could not read asked a node to release")
	pastID, err := libp2ppeer.Decode(past)
	require.NoError(t, err)
	faulted := c.mn.Faulted(srv.host.ID(), pastID)
	require.Error(t, rpctest.Sent(t, func() error { return srv.release(ctx, past, "worker", d.service, pol) }),
		"a release whose answer could not be kept was not said")
	if c.mn.Faulted(srv.host.ID(), pastID) == faulted {
		require.Equal(t, []string{d.service}, second.released(), "the node was not asked")
	} else {
		// A release whose answer the network lost was made, and is asked again.
		require.Equal(t, []string{d.service}, slices.Compact(second.released()), "the node was not asked")
	}

	h := handler{srv}
	_, err = h.Advise(ctx, connect.NewRequest(&placementv1.AdviseRequest{Service: "worker", Resources: []string{"api.example.com"}}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "advice read of nothing: %v", err)
	_, err = h.Provision(ctx, connect.NewRequest(&placementv1.ProvisionRequest{Service: "worker", Resource: "api.example.com"}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a grant read of nothing: %v", err)
	_, err = h.Listeners(ctx, connect.NewRequest(&placementv1.ListenersRequest{}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "listeners read of nothing: %v", err)

	// Its database closed under it, the node answers nothing more; closed, the kernel
	// asks it nothing.
	srv.Close()
	_, err = h.Listeners(ctx, connect.NewRequest(&placementv1.ListenersRequest{}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a closed placement answered: %v", err)
}

// Placement is found as its client looks for it, and is not made on a node whose
// configuration it cannot read.
func TestPlacementIsWhatItsClientLooksFor(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	s, err := New(servicetest.As(in, client.Descriptor.Name))
	require.NoError(t, err)
	require.Equal(t, client.Descriptor, s.Descriptor())

	in.Configure(client.Descriptor.Name, unreadable)
	_, err = New(servicetest.As(in, client.Descriptor.Name))
	require.ErrorIs(t, err, errUnreadable)
}

var errUnreadable = errors.New("the node's configuration cannot be read")

func unreadable(any) error { return errUnreadable }

// A stale service that cannot be reached is forgotten once it has been silent longer
// than the policy keeps it; one still reporting is kept.
func TestAServiceGoneLongEnoughIsForgotten(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, quick())
	s := c.leader().store
	// A gateway is still reporting only while the network carries its reports, so what
	// placement keeps of it is read of a run the network carried whole between it and
	// placement, made again on new nodes until one was.
	var gone resent
	for {
		var goneAt *servicetest.Instance
		gone, goneAt = c.outside()
		alive, aliveAt := c.outside()
		faulted := c.mn.Faulted(aliveAt.ID(), c.nodes[0].ID())
		require.NoError(t, gone.Update(ctx, "worker", client.Report{Room: 0.5, Placements: []client.Placement{{Resource: "r"}}}))
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		go func() {
			for {
				if err := alive.Update(ctx, "gateway", client.Report{Room: 0.5, Placements: []client.Placement{{Resource: "api.example.com"}}}); err != nil && ctx.Err() == nil {
					t.Logf("reporting: %v", err)
				}
				select {
				case <-stop:
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		}()

		require.Eventually(t, func() bool {
			_, ok, err := s.sightOf(ctx, goneAt.ID().String(), "worker")
			return err == nil && !ok
		}, 10*time.Second, 20*time.Millisecond, "a worker gone longer than the policy was kept")
		_, ok, err := s.sightOf(ctx, aliveAt.ID().String(), "gateway")
		require.NoError(t, err)
		if c.mn.Faulted(aliveAt.ID(), c.nodes[0].ID()) == faulted {
			require.True(t, ok, "a gateway still reporting was forgotten")
			break
		}
	}

	require.NoError(t, gone.Update(ctx, "worker", client.Report{Room: 0.5}))
	time.Sleep(quick().PlacementGone)
	leader := c.leader()
	at := leader.store.now()
	leader.sweep(ctx)
	st, err := read(ctx, leader.db)
	require.NoError(t, err)
	(&kernel{t: t}).swept(st, at, quick().PlacementGone)
}

func TestASweepIsEveryPositiveTime(t *testing.T) {
	_, err := New(servicetest.As(servicetest.New(t, peertest.Net(t)), client.Descriptor.Name), withSweep(0))
	require.ErrorContains(t, err, "positive")
}

// A reader that drops an answer releases it on the node it was bound on.
func TestADroppedAnswerIsReleased(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, cm.Defaults())
	// The answer is bound on the reader's session and let go by a call of its own, so
	// both are read of a run the network carried whole between the reader and placement,
	// made again with a new reader and resource until one was.
	for run := 0; ; run++ {
		reader, readerAt := c.outside()
		resource := fmt.Sprintf("api%d.example.com", run)
		require.Eventually(t, func() bool { return reader.Live() == 1 }, 30*time.Second, 20*time.Millisecond, "the reader never held a session")
		faulted := c.mn.Faulted(readerAt.ID(), c.nodes[0].ID())
		_, err := reader.Advise(ctx, "worker", resource)
		require.NoError(t, err)
		kept := reader.Kept()
		reader.Drop("worker", resource)
		require.Equal(t, 0, reader.Kept())
		intact := func() bool { return c.mn.Faulted(readerAt.ID(), c.nodes[0].ID()) == faulted }
		require.Eventually(t, func() bool { return !intact() || !c.places[0].watches.Watching(placementKey("worker", resource)) },
			10*time.Second, 20*time.Millisecond, "the answer a reader dropped is still bound")
		if intact() {
			require.Equal(t, 1, kept, "the advice was not cached")
			break
		}
	}
	res, err := handler{c.places[0]}.Forget(ctx, connect.NewRequest(&protocolcachev1.ForgetRequest{Session: "gone", Entries: []uint64{1}}))
	require.NoError(t, err)
	require.NotNil(t, res.Msg)
}

// A sweep over a database that cannot be read stops, and a stale service that
// cannot be checked is left for the next one.
func TestASweepThatCannotReadStops(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, quick())
	srv := c.places[0]
	worker, at := c.outside()
	require.NoError(t, worker.Update(ctx, "worker", client.Report{Room: 0.5}))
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
	c := newCloud(t, 1, cm.Defaults())
	beside := client.New(c.nodes[0].Node)
	t.Cleanup(func() { beside.Close() })
	require.NoError(t, beside.Update(ctx, "worker", client.Report{Room: 0.5, Placements: []client.Placement{{Resource: "r"}}}))
	cs, err := beside.Advise(ctx, "worker", "r")
	require.NoError(t, err)
	require.Equal(t, []client.Candidate{{Peer: c.nodes[0].ID(), Holds: true, Room: 0.5}}, cs, "a report made beside placement is the node's own")
	require.NoError(t, c.places[0].Close())
	// Asked of a resource it never cached: "r"'s answer is the reader's until its
	// session is seen to end, or for a moment when none watched it.
	_, err = beside.Advise(ctx, "worker", "s")
	require.Error(t, err)
}

// constant reports the same thing each time it is asked.
type constant client.Report

func (c constant) Report() client.Report { return client.Report(c) }

// starting is what a test's service reports, which it changes as a running one would
// once it starts what it was granted.
type starting struct {
	mu sync.Mutex
	r  client.Report
}

func (h *starting) Report() client.Report {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.r
}

func (h *starting) hold(resource string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.r.Placements = append(h.r.Placements, client.Placement{Resource: resource})
}

// reporting has cl report what r says for service on a short interval, as a running
// service does, until the test ends.
func reporting(t *testing.T, cl *client.Client, service string, r client.Reports) {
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
	c := newCloud(t, 1, cm.Defaults())
	worker, at := c.outside()
	reporting, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Reporting(reporting, "proxy", 20*time.Millisecond, constant{
			Room: 0.5, Handling: 7, Addresses: []string{"203.0.113.7"},
			Placements: []client.Placement{{Resource: "db.shop.example.com", Port: 40001, Protocol: "postgres", Transport: "tcp"}},
		})
	}()
	s := c.leader().store
	require.Eventually(t, func() bool {
		seen, ok, err := s.sightOf(ctx, at.ID().String(), "proxy")
		return err == nil && ok && seen.handling == 7
	}, 10*time.Second, 20*time.Millisecond, "the report never arrived")
	cs, err := worker.Advise(ctx, "proxy", "db.shop.example.com")
	require.NoError(t, err)
	require.Equal(t, []client.Candidate{{Peer: at.ID(), Holds: true, Room: 0.5, Handling: 7, Addresses: []string{"203.0.113.7"}, Port: 40001, Protocol: "postgres", Transport: "tcp"}}, cs)
	stop()
	<-done

	alone := client.New(servicetest.New(t, c.mn).Node)
	t.Cleanup(func() { alone.Close() })
	ended, end := context.WithCancel(ctx)
	end()
	alone.Reporting(ended, "proxy", time.Hour, constant{})
}

// Of the proxies listening for a name, clients are sent to the least busy, and to
// more of them only once every one in use is past the region's load: what dns
// answers with.
func TestClientsGoToTheNextProxyOnceOneIsBusy(t *testing.T) {
	ctx := t.Context()
	region := cm.Defaults()
	region.PlacementLoad = 10
	c := newCloud(t, 1, region)
	first, firstAt := c.outside()
	second, secondAt := c.outside()
	socket := func(port int) []client.Placement {
		return []client.Placement{{Resource: "db.example.com", Port: port, Protocol: "postgres", Transport: "tcp"}}
	}
	require.NoError(t, first.Update(ctx, "proxy", client.Report{Room: 0.9, Handling: 1, Placements: socket(40001)}))
	require.NoError(t, second.Update(ctx, "proxy", client.Report{Room: 0.9, Handling: 2, Placements: socket(40002)}))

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

	require.NoError(t, first.Update(ctx, "proxy", client.Report{Room: 0.9, Handling: 50, Placements: socket(40001)}))
	require.Eventually(t, func() bool { return slices.Equal(used(), []libp2ppeer.ID{secondAt.ID()}) }, 10*time.Second, 20*time.Millisecond,
		"clients kept going to the busy proxy")

	require.NoError(t, second.Update(ctx, "proxy", client.Report{Room: 0.9, Handling: 60, Placements: socket(40002)}))
	require.Eventually(t, func() bool { return len(used()) == 2 }, 10*time.Second, 20*time.Millisecond,
		"both busy, clients were not sent to both")
}

// A stateful service is held between its scale's bounds: its floor is carried before
// any request, and its ceiling is counted on the leader, where a grant is written in
// the commit that counted the others, so two nodes asking at once cannot both pass it.
func TestAServiceIsCarriedWithinItsScale(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 3, cm.Defaults())
	project, whoami := publishMounting(c)
	handle := specs.Handle(project, "prod", whoami)

	// THE WORKERS KEEP REPORTING, as running ones do, and the first reports what it was
	// granted once it starts it.
	first, firstAt := c.outside()
	second, secondAt := c.outside()
	firstHolds := &starting{r: client.Report{Room: 0.9}}
	reporting(t, first.Client, "worker", firstHolds)
	reporting(t, second.Client, "worker", constant{Room: 0.5})

	carrying := func(cl resent, self libp2ppeer.ID) bool {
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
	provision := func(p *server) (*connect.Response[placementv1.ProvisionResponse], error) {
		conn, err := rpc.NewClient(secondAt.Host(), p.host.ID(), client.Protocol)
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		return placementv1connect.NewPlacementServiceClient(conn.HTTP(), conn.URL(), codec.Option()).
			Provision(ctx, connect.NewRequest(&placementv1.ProvisionRequest{Service: "worker", Resource: handle}))
	}
	res, err := rpctest.Again(t, func() (*connect.Response[placementv1.ProvisionResponse], error) {
		var res *connect.Response[placementv1.ProvisionResponse]
		err := c.onFollower(secondAt, func(i int) (err error) {
			res, err = provision(c.places[i])
			return err
		})
		return res, err
	})
	require.NoError(t, err)
	require.False(t, res.Msg.GetAllowed(), "a second instance was granted past the ceiling")
	require.Equal(t, "already at its most instances, 1", res.Msg.GetReason())

	ok, _, err = first.Provision(ctx, "worker", handle)
	require.NoError(t, err)
	require.True(t, ok, "the node granted it was refused it again")
}
