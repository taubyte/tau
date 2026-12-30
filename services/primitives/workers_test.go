package primitives

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
	"github.com/taubyte/tau/services/worker/workertest"
)

// aCron is one schedule with EVERY FIELD SET, so the translation below is checked
// against the shape rather than against the fields somebody remembered.
func aCron() worker.Schedule {
	return worker.Schedule{
		Handle:    "shop/prod/QmNightly",
		ID:        "QmNightly",
		Name:      "nightly",
		Scope:     []string{"billing"},
		Path:      "/billing/nightly",
		Spec:      "0 3 * * *",
		Timezone:  "Europe/Paris",
		OnOverlap: "skip",
		Jitter:    30 * time.Second,
		Fires: []worker.Callee{{
			Address: worker.Target{Project: "shop", Environment: "prod", Scope: []string{"billing"}, Kind: "function", Name: "invoice"},
			Handle:  "shop/prod/QmInvoice",
		}},
		Starts:  []invoke.Grant{{Kind: "sync", Label: "steps", Handle: "shop/prod/QmSteps"}},
		Refused: "one edge named nothing",
	}
}

func TestEveryFieldOfAScheduleCrosses(t *testing.T) {
	got := schedulesOf([]worker.Schedule{aCron()})
	require.Len(t, got, 1)

	// THE ASSERTION IS OVER THE DESTINATION'S OWN FIELDS, so a field added to the
	// service's shape and forgotten here fails rather than being a zero nobody
	// noticed.
	value := reflect.ValueOf(got[0])
	for i := range value.NumField() {
		require.False(t, value.Field(i).IsZero(), "%s did not cross from the worker's schedule", value.Type().Field(i).Name)
	}

	from, to := aCron(), got[0]
	require.Equal(t, from.Handle, to.Handle)
	require.Equal(t, from.ID, to.ID)
	require.Equal(t, from.Name, to.Name)
	require.Equal(t, from.Path, to.Path)
	require.Equal(t, from.Spec, to.Spec)
	require.Equal(t, from.Timezone, to.Timezone)
	require.Equal(t, from.OnOverlap, to.OnOverlap)
	require.Equal(t, from.Jitter, to.Jitter)
	require.Equal(t, from.Starts, to.Starts)
	require.Equal(t, from.Refused, to.Refused)
	require.Equal(t, []Target{{Project: "shop", Environment: "prod", Scope: []string{"billing"}, Kind: "function", Name: "invoice", Handle: "shop/prod/QmInvoice"}}, to.Fires)
}

func TestACronThatFiresNothingStillCrosses(t *testing.T) {
	got := schedulesOf([]worker.Schedule{{Handle: "shop/prod/QmIdle", Name: "idle", Refused: "every edge was refused"}})
	require.Len(t, got, 1)
	require.Empty(t, got[0].Fires)
	require.Empty(t, got[0].Starts)
	require.Equal(t, "every edge was refused", got[0].Refused)
	require.Empty(t, schedulesOf(nil))
}

// deaf is a worker that lists no crons: its Crons takes nothing, so it is not the
// method the worker's protocol asks, and it answers nothing a clock asks.
type deaf struct{ firing }

func (deaf) Crons() {}

// filling is a worker that has no room when it is the first a fire reaches: the
// workers share one room, which the first to be asked finds taken.
type filling struct {
	firing
	taken *atomic.Bool
}

func (f *filling) Invoke(ctx context.Context, at worker.Target, req *invoke.Request) (*invoke.Response, error) {
	if f.taken.CompareAndSwap(false, true) {
		return nil, invoke.ErrAtCapacity
	}
	return f.firing.Invoke(ctx, at, req)
}

// A FIRE A FULL WORKER REFUSED RAN NOTHING, so it goes on to a worker with room,
// whichever the clock reaches first.
func TestAFireAFullWorkerRefusesGoesToOneWithRoom(t *testing.T) {
	n := newNetwork(t)
	taken := &atomic.Bool{}
	ran := &fires{status: 200}
	var workers []*servicetest.Instance
	for range 2 {
		workers = append(workers, n.worker(t, &filling{firing: firing{held: &listing{}, fired: ran}, taken: taken}))
	}
	in := n.instance(t)
	w := workersAt(t, in)
	faults := func() uint64 {
		return n.mn.Faulted(in.ID(), workers[0].ID()) + n.mn.Faulted(in.ID(), workers[1].ID()) + n.mn.Faulted(in.ID(), n.placementAt.ID())
	}

	// A fire the network carried intact is the case; one it faulted ran at most once,
	// and is fired again. Each begins once both workers are found: a fault before it
	// may leave one doubted for a while, and a fire begun without it reads as intact.
	for intact := 0; intact < 4; {
		require.Eventually(t, func() bool { return len(discovery.Find(in, worker.Protocol).Known()) == 2 }, 10*time.Second, 10*time.Millisecond)
		taken.Store(false)
		before, runs := faults(), len(ran.seen())
		res, err := w.Fire(t.Context(), Target{Project: "shop", Environment: "prod", Kind: "function", Name: "nightly"}, &invoke.Request{})
		if faults() != before {
			require.LessOrEqual(t, len(ran.seen()), runs+1, "a faulted fire ran twice")
			if err == nil {
				require.Equal(t, 200, res.Status)
			} else {
				require.True(t, rpctest.SendAgain(err), "a faulted fire answered what no caller sends again: %s", err)
			}
			continue
		}
		require.NoError(t, err, "fire %d", intact)
		require.Equal(t, 200, res.Status)
		require.True(t, taken.Load(), "fire %d reached a full worker first", intact)
		require.Len(t, ran.seen(), runs+1, "fire %d ran once, on the worker with room", intact)
		intact++
	}
}

// A FIRE GOES TO THE WORKER HOLDING AN INSTANCE OF ITS TARGET, named to placement by
// the handle the worker listing the cron gave it, ahead of the deployment's top
// worker, which would have to start one.
func TestAFireGoesToAWorkerWithItsTargetHot(t *testing.T) {
	n := newNetwork(t)
	advice := n.placement
	s := nightly("0 3 * * *")
	s.Fires[0].Handle = specs.Handle(projectID, "prod", "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8")
	held := &listing{schedules: []Schedule{s}}
	cold, hot := &fires{status: 200}, &fires{status: 200}
	coldAt, hotAt := n.instance(t), n.instance(t)
	workertest.Serve(t, coldAt, &firing{held: held, fired: cold})
	workertest.Serve(t, hotAt, &firing{held: held, fired: hot})
	advice.Set(service.Worker, placements.Deployment(projectID, "prod"), placements.Advice{Candidates: []placements.Candidate{
		{Peer: coldAt.ID(), Holds: true}, {Peer: hotAt.ID()},
	}})
	advice.Set(service.Worker, s.Fires[0].Handle, placements.Advice{Candidates: []placements.Candidate{
		{Peer: hotAt.ID(), Holds: true}, {Peer: coldAt.ID()},
	}})

	h := startingIn(t, n, newCluster())
	h.turn(t, at(2, 30))
	faults := func() uint64 {
		var sum uint64
		for _, o := range []*servicetest.Instance{n.placementAt, coldAt, hotAt} {
			sum += n.mn.Faulted(h.in.ID(), o.ID())
		}
		return sum
	}

	// A turn the network carried intact is the case. One it faulted fired once, on one
	// worker or the other, and the next day's turn is the case again.
	for day := time.Duration(0); ; day += 24 * time.Hour {
		before, hots, colds := faults(), len(hot.seen()), len(cold.seen())
		h.turn(t, at(3, 0).Add(day))
		require.Eventually(t, func() bool { return len(hot.seen())+len(cold.seen()) == hots+colds+1 && idle(t, h, s) },
			5*time.Second, 10*time.Millisecond)
		if faults() == before {
			require.Len(t, hot.seen(), hots+1)
			require.Len(t, cold.seen(), colds, "the deployment's top worker was asked, though it holds no instance")
			break
		}
	}
	require.Contains(t, advice.Asked(), s.Fires[0].Handle)
}

// workersAt is the workers as the clock on in reaches them.
func workersAt(t *testing.T, in *servicetest.Instance) *workersOn {
	t.Helper()
	placed, err := worker.New(in.Node)
	require.NoError(t, err)
	advice := placements.New(in.Node)
	t.Cleanup(func() {
		placed.Close()
		advice.Close()
	})
	return &workersOn{node: in.Node, advice: advice, placed: placed}
}

// fireAnswer is what one fire answered.
type fireAnswer struct {
	res *invoke.Response
	err error
}

// A FIRE MADE WHILE PLACEMENT NAMES NO WORKER RAN NOWHERE, so it is sent again, and
// placement asked again, until a worker it names takes it, rather than put off as one
// a worker refused.
func TestAFireMadeWhileNoWorkerIsPlacedWaitsForOne(t *testing.T) {
	for {
		n := newNetwork(t)
		in := n.instance(t)
		w := workersAt(t, in)
		require.False(t, w.found())

		answered := make(chan fireAnswer, 1)
		go func() {
			res, err := w.Fire(t.Context(), Target{Project: "shop", Environment: "prod", Kind: "function", Name: "nightly"}, &invoke.Request{})
			answered <- fireAnswer{res, err}
		}()
		time.Sleep(300 * time.Millisecond)
		ran := &fires{status: 200}
		at := n.worker(t, &firing{held: &listing{}, fired: ran})
		got := <-answered
		require.LessOrEqual(t, len(ran.seen()), 1, "a fire ran twice")
		if n.mn.Faulted(in.ID(), at.ID()) != 0 || n.mn.Faulted(in.ID(), n.placementAt.ID()) != 0 {
			continue
		}
		require.NoError(t, got.err, "a fire made before any worker was found was not sent again")
		require.Equal(t, 200, got.res.Status)
		require.Len(t, ran.seen(), 1)
		return
	}
}

// A worker that cannot list crons is passed over for one that can, and no worker is
// no listing at all rather than an empty one.
func TestCronsAreAskedOfAWorkerThatAnswers(t *testing.T) {
	n := newNetwork(t)
	alone := workersAt(t, n.instance(t))
	require.False(t, alone.found())
	// A listing that reaches no worker is asked again for as long as its caller
	// waits, so this caller waits a moment.
	waiting, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer stop()
	none, err := alone.Schedules(waiting)
	require.ErrorIs(t, err, worker.ErrNoneFound)
	require.Nil(t, none)

	workertest.Serve(t, n.instance(t), &deaf{firing{held: &listing{}, fired: &fires{}}})
	workertest.Serve(t, n.instance(t), &firing{held: &listing{schedules: []Schedule{nightly("0 3 * * *")}}, fired: &fires{}})
	in := n.instance(t)
	w := workersAt(t, in)
	require.Eventually(t, func() bool { return len(discovery.Find(in, worker.Protocol).Known()) == 2 }, 10*time.Second, 10*time.Millisecond)
	require.True(t, w.found())
	got, err := w.Schedules(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, nightly("0 3 * * *").Handle, got[0].Handle)
}
