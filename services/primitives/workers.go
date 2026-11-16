package primitives

import (
	"context"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/worker/engine"
	"github.com/taubyte/tau/services/worker/placement"
)

// workersOn is the workers the clock fires through, found by discovery: which crons
// exist, asked of a worker, and each fire run where placement advises.
type workersOn struct {
	h      service.Host
	placed *placement.Workers
}

var _ Workloads = (*workersOn)(nil)

// found is whether discovery finds a worker to ask.
func (w *workersOn) found() bool { return len(w.h.Find(engine.Protocol).Known()) > 0 }

// Schedules is every cron in the deployments placed in this region, as the first
// worker that answers lists them; none when no worker can.
func (w *workersOn) Schedules(ctx context.Context) []Schedule {
	for _, id := range w.h.Find(engine.Protocol).Known() {
		c, err := engine.NewClient(w.h.Peer().Host(), id)
		if err != nil {
			continue
		}
		crons, err := c.Crons(ctx)
		c.Close()
		if err != nil {
			continue
		}
		return schedulesOf(crons)
	}
	return nil
}

func (w *workersOn) Fire(ctx context.Context, at Target, req *invoke.Request) (*invoke.Response, error) {
	return w.placed.Invoke(ctx, specs.Address{
		Project: at.Project, Environment: at.Environment, Scope: at.Scope, Kind: at.Kind, Name: at.Name,
	}, req)
}

// schedulesOf is crons as a worker lists them, in this service's shape: every field
// crosses, since a lost timezone fires a nightly job at the right time in the wrong
// place.
func schedulesOf(crons []engine.Schedule) []Schedule {
	out := make([]Schedule, 0, len(crons))
	for _, s := range crons {
		fires := make([]Target, 0, len(s.Fires))
		for _, at := range s.Fires {
			fires = append(fires, Target{Project: at.Project, Environment: at.Environment, Scope: at.Scope, Kind: at.Kind, Name: at.Name})
		}
		out = append(out, Schedule{
			Handle: s.Handle, Name: s.Name, ID: s.ID, Path: s.Path,
			Spec: s.Spec, Timezone: s.Timezone, OnOverlap: s.OnOverlap, Jitter: s.Jitter,
			Fires: fires, Starts: s.Starts, Refused: s.Refused,
		})
	}
	return out
}
