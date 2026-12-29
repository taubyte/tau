package primitives

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	worker "github.com/taubyte/tau/services/worker/client"
)

// workersOn is the workers the clock fires through, found by discovery: which crons
// exist, asked of a worker, and each fire run where placement advises.
type workersOn struct {
	node   taupeer.Node
	placed *worker.Client
}

var _ Workloads = (*workersOn)(nil)

// found is whether discovery finds a worker to ask.
func (w *workersOn) found() bool { return len(discovery.Find(w.node, worker.Protocol).Known()) > 0 }

// Schedules is every cron in the deployments placed in this region, as the first
// worker that answers lists them. A listing is a read, so one the network failed,
// reaching no worker or losing its answer, is asked again until a worker answers or
// ctx ends; what a worker answered is the answer.
func (w *workersOn) Schedules(ctx context.Context) ([]Schedule, error) {
	var (
		crons []worker.Schedule
		err   error
	)
	rpc.Retry{}.Do(ctx, func() error {
		crons, err = w.placed.Crons(ctx)
		if faulted(err) {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return schedulesOf(crons), nil
}

// Fire runs a fire where placement advises, naming its target by the handle the
// worker listing the cron gave it. A fire that reached no worker ran nowhere, so it
// is sent again until one takes it or ctx, the claim's budget, ends.
func (w *workersOn) Fire(ctx context.Context, at Target, req *invoke.Request) (*invoke.Response, error) {
	callee := worker.Callee{Address: specs.Address{
		Project: at.Project, Environment: at.Environment, Scope: at.Scope, Kind: at.Kind, Name: at.Name,
	}, Handle: at.Handle}
	var (
		res *invoke.Response
		err error
	)
	rpc.Retry{}.Do(ctx, func() error {
		res, err = w.placed.Invoke(ctx, callee, req)
		if reachedNone(err) {
			return err
		}
		return nil
	})
	return res, err
}

// faulted is a call the network failed: one that reached nothing, or whose answer was
// lost on the way. Nothing a service answered is.
func faulted(err error) bool {
	return reachedNone(err) || connect.CodeOf(err) == connect.CodeUnavailable && !connect.IsWireError(err)
}

// reachedNone is a call no worker took: one that never reached a worker, or made
// while discovery found none to ask.
func reachedNone(err error) bool {
	return rpc.Unreached(err) || errors.Is(err, worker.ErrNoneReady)
}

// schedulesOf is crons as a worker lists them, in this service's shape: every field
// crosses, since a lost timezone fires a nightly job at the right time in the wrong
// place.
func schedulesOf(crons []worker.Schedule) []Schedule {
	out := make([]Schedule, 0, len(crons))
	for _, s := range crons {
		fires := make([]Target, 0, len(s.Fires))
		for _, at := range s.Fires {
			fires = append(fires, Target{Project: at.Project, Environment: at.Environment, Scope: at.Scope, Kind: at.Kind, Name: at.Name, Handle: at.Handle})
		}
		out = append(out, Schedule{
			Handle: s.Handle, Name: s.Name, ID: s.ID, Path: s.Path,
			Spec: s.Spec, Timezone: s.Timezone, OnOverlap: s.OnOverlap, Jitter: s.Jitter,
			Fires: fires, Starts: s.Starts, Refused: s.Refused,
		})
	}
	return out
}
