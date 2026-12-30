package primitives

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

// workersOn is the workers the clock fires through: which crons exist, asked of a
// worker discovery finds, and each fire run on the workers placement names.
type workersOn struct {
	node   taupeer.Node
	advice *placements.Client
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

// Fire runs a fire on the workers placement names for its target, asked through this
// service's placement client by the handle the worker listing the cron gave it. A
// fire that reached no worker ran nowhere, nothing placed and placement out of reach
// included, so it is sent again, placement asked again each time, until one takes it
// or ctx, the claim's budget, ends.
func (w *workersOn) Fire(ctx context.Context, at Target, req *invoke.Request) (*invoke.Response, error) {
	address := specs.Address{
		Project: at.Project, Environment: at.Environment, Scope: at.Scope, Kind: at.Kind, Name: at.Name,
	}
	var (
		res *invoke.Response
		err error
	)
	rpc.Retry{}.Do(ctx, func() error {
		var ids []libp2ppeer.ID
		if ids, err = w.advice.Workers(ctx, at.Handle, at.Project, at.Environment); err == nil {
			res, err = w.placed.Invoke(ctx, worker.Placed{Address: address, Workers: ids}, req)
		}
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

// reachedNone is a call no worker took: one that never reached a worker, one
// placement named none for or could not be asked about, or a listing made while
// discovery found none to ask.
func reachedNone(err error) bool {
	return rpc.Unreached(err) || errors.Is(err, worker.ErrNoneFound) || errors.Is(err, worker.ErrNoneNamed) ||
		errors.Is(err, placements.ErrNonePlaced) || errors.Is(err, placements.ErrUnreachable)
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
