package engine

import (
	"context"
	"fmt"
	"sort"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/worker/client"
)

// Schedules answers what this node should fire, the cron half of consume.go. A cron
// runs nothing; its access block names what it fires. The schedule, zone, overlap
// policy and jitter are carried as written; services/primitives/cron.go acts on them.

// cronKind is the vocabulary's name for a schedule.
const cronKind = specs.KindCron

// Schedules is every cron in the deployments this node already holds.
func (s *Service) Schedules(ctx context.Context) []Schedule {
	return s.SchedulesOf(ctx, s.projects.Keys())
}

// SchedulesOf is every cron in deployments, each read as this node reads any project;
// one it cannot read holds none.
func (s *Service) SchedulesOf(ctx context.Context, deployments []manifests.Deployment) []Schedule {
	var out []Schedule
	for _, at := range deployments {
		proj, _, err := s.projects.At(ctx, at)
		if err != nil {
			continue
		}
		eachScope(proj, nil, func(scope []string) {
			out = append(out, schedulesIn(proj, at.Project, at.Environment, scope)...)
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Handle < out[j].Handle })
	return out
}

// schedulesIn is every cron in one scope.
func schedulesIn(proj *specs.Project, name, environment string, scope []string) []Schedule {
	names, err := proj.Names(scope, cronKind)
	if err != nil {
		return nil
	}

	var out []Schedule
	for _, cron := range names {
		if s, ok := scheduleOf(proj, name, environment, scope, cron); ok {
			out = append(out, s)
		}
	}
	return out
}

// scheduleOf reads one cron.
func scheduleOf(proj *specs.Project, name, environment string, scope []string, cron string) (Schedule, bool) {
	resource, id, err := proj.Resource(scope, cronKind, cron)
	if err != nil {
		return Schedule{}, false
	}

	declared := specs.ReadCron(resource)
	spec := declared.Schedule
	if spec == "" {
		// Required by the vocabulary, so this is a compiled object that did not
		// come from tcc. Firing it would mean inventing a schedule.
		return Schedule{}, false
	}

	out := Schedule{
		Handle:    specs.Handle(name, environment, id),
		ID:        id,
		Name:      cron,
		Scope:     scope,
		Path:      specs.PathOf(scope, cron),
		Spec:      spec,
		Timezone:  declared.Timezone,
		OnOverlap: declared.OnOverlap,
	}
	if jitter := declared.Jitter; jitter != nil {
		out.Jitter = *jitter
	}

	// What it fires is its access block, so every kind is read.
	for _, kind := range schema.Kinds() {
		for _, reach := range resource.Reaches(kind) {
			// A workflow is started, not invoked: firing it sends to its first step.
			if kind == workflowKind && contains(reach.Ops, opStart) {
				grant, err := startGrant(proj, name, environment, scope, reach)
				if err != nil {
					if out.Refused == "" {
						out.Refused = err.Error()
					}
					continue
				}
				out.Starts = append(out.Starts, grant)
				continue
			}

			if why := unfireable(kind, reach); why != "" {
				if out.Refused == "" {
					out.Refused = why
				}
				continue
			}
			at, fired := specs.RefPath(scope, reach.Target())
			out.Fires = append(out.Fires, client.CalleeOf(proj, Target{
				Project:     name,
				Environment: environment,
				Scope:       at,
				Kind:        kind,
				Name:        fired,
			}))
		}
	}

	if len(out.Fires) == 0 && len(out.Starts) == 0 && out.Refused == "" {
		// A cron that edges to nothing is a clock nobody set an alarm on. It is
		// legal and it is not something to run a loop for.
		return Schedule{}, false
	}
	return out, true
}

// startGrant is the grant a cron spends to begin a run: the first step's queue
// grant, since a grant handled by the workflow's id names a queue nothing drains.
// Built by invoke.StartGrant, as wasm's `workflow.start` is.
func startGrant(proj *specs.Project, name, environment string, scope []string, reach specs.Reach) (invoke.Grant, error) {
	target, id, err := proj.Reached(scope, reach)
	if err != nil {
		return invoke.Grant{}, err
	}

	grant := invoke.Grant{
		Kind:   reach.Kind,
		Label:  reach.Label,
		Handle: specs.Handle(name, environment, id),
		Ops:    reach.Ops,
	}
	if err := startedBy(proj, Target{Project: name, Environment: environment}, target, id, &grant); err != nil {
		return invoke.Grant{}, err
	}
	if grant.Refused != "" {
		return invoke.Grant{}, fmt.Errorf("%s", grant.Refused)
	}

	queued, ok := invoke.StartGrant(grant)
	if !ok {
		return invoke.Grant{}, fmt.Errorf(
			"workflow %q records no queue to start at, so a tick has nowhere to land", reach.Label)
	}
	return queued, nil
}

// unfireable says why a target cannot be invoked on a tick, or "" when it can. A kind
// with no engines cannot be fired.
func unfireable(kind string, reach specs.Reach) string {
	if len(schema.EnginesOf(kind)) == 0 {
		return fmt.Sprintf("this cron fires %s %q, and nothing in this cloud runs a %s",
			kind, reach.Label, kind)
	}
	return ""
}
