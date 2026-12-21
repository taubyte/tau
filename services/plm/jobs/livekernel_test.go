package jobs

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/plm/run"
)

// liveKernel rechecks what a deployment's resource runs: the cid Live answers, which
// is the one a worker reads. It knows what each run was asked to build and the bytes
// it handed over, reads a job's status as a caller does, the asset store's bytes by
// cid, and Live's answer, and decides nothing the records decide: no key, no fold,
// no ordering of rows.
//
//   - held: an answer names bytes the asset store holds, which a run built;
//   - identity: those bytes were built for the project, environment and resource
//     asked about, never another's;
//   - provenance: the job that built them succeeded;
//   - recency: no job that built that resource succeeded after it did;
//   - presence: a resource is answered once a job building it succeeded, and is
//     NotFound until then.
type liveKernel struct {
	mu        sync.Mutex
	universe  []deployedResource
	runs      map[string]builtRun
	succeeded map[string]int
	round     int
}

// deployedResource is one resource of one deployment, what Live is asked about.
type deployedResource struct {
	project, environment, resource string
}

func (d deployedResource) String() string {
	return d.project + "/" + d.environment + "/" + d.resource
}

// builtRun is what one run was asked to build for one resource: the content it hands
// over names it, so the bytes behind a cid say which run made them.
type builtRun struct {
	deployedResource
	job string
}

func (b builtRun) content() string {
	return "built " + b.String() + " in job " + b.job
}

// liveView is what the kernel reads.
type liveView interface {
	live(ctx context.Context, d deployedResource) (string, error)
	held(cid string) ([]byte, bool)
	succeeded(id string) (bool, error)
}

type liveRule string

const (
	liveHeld       liveRule = "held"
	liveIdentity   liveRule = "identity"
	liveProvenance liveRule = "provenance"
	liveRecency    liveRule = "recency"
	livePresence   liveRule = "presence"
)

// liveViolation is one broken promise: which, about which resource, and what was
// found.
type liveViolation struct {
	rule   liveRule
	at     deployedResource
	detail string
}

func (v liveViolation) String() string {
	return string(v.rule) + ": " + v.at.String() + ": " + v.detail
}

// newLiveKernel asks about every resource of every environment of every project
// named, built or not.
func newLiveKernel(projects, environments, resources []string) *liveKernel {
	k := &liveKernel{runs: map[string]builtRun{}, succeeded: map[string]int{}}
	for _, p := range projects {
		for _, e := range environments {
			for _, r := range resources {
				k.universe = append(k.universe, deployedResource{project: p, environment: e, resource: r})
			}
		}
	}
	return k
}

// built is a run asked by w handing over resource: the content it hands over.
func (k *liveKernel) built(w run.Work, resource string) string {
	b := builtRun{
		deployedResource: deployedResource{project: w.ProjectID, environment: w.Environment, resource: resource},
		job:              w.JobID,
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.runs[b.content()] = b
	return b.content()
}

// observe is one round: which jobs have succeeded since the last, then every
// resource's answer against them.
func (k *liveKernel) observe(ctx context.Context, v liveView) ([]liveViolation, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.round++

	for _, b := range k.runs {
		if _, ok := k.succeeded[b.job]; ok {
			continue
		}
		ok, err := v.succeeded(b.job)
		if err != nil {
			return nil, err
		}
		if ok {
			k.succeeded[b.job] = k.round
		}
	}

	var out []liveViolation
	for _, d := range k.universe {
		out = append(out, k.check(ctx, v, d)...)
	}
	return out, nil
}

// newest is the round the last job building d succeeded in, and the jobs that did.
func (k *liveKernel) newest(d deployedResource) (int, []string) {
	round, jobs := 0, []string{}
	for _, b := range k.runs {
		at, ok := k.succeeded[b.job]
		if !ok || b.deployedResource != d {
			continue
		}
		switch {
		case at > round:
			round, jobs = at, []string{b.job}
		case at == round:
			jobs = append(jobs, b.job)
		}
	}
	slices.Sort(jobs)
	return round, jobs
}

func (k *liveKernel) check(ctx context.Context, v liveView, d deployedResource) []liveViolation {
	refuse := func(rule liveRule, format string, args ...any) []liveViolation {
		return []liveViolation{{rule: rule, at: d, detail: fmt.Sprintf(format, args...)}}
	}
	round, jobs := k.newest(d)

	cid, err := v.live(ctx, d)
	if connect.CodeOf(err) == connect.CodeNotFound {
		if round > 0 {
			return refuse(livePresence, "nothing answered, and %s succeeded building it", strings.Join(jobs, ", "))
		}
		return nil
	}
	if err != nil {
		return refuse(livePresence, "the answer failed: %v", err)
	}

	raw, ok := v.held(cid)
	if !ok {
		return refuse(liveHeld, "%s is held by no asset store", cid)
	}
	b, ok := k.runs[string(raw)]
	if !ok {
		return refuse(liveHeld, "%s holds bytes no run built", cid)
	}
	if b.deployedResource != d {
		return refuse(liveIdentity, "%s was built for %s, by job %s", cid, b.deployedResource, b.job)
	}
	at, ok := k.succeeded[b.job]
	if !ok {
		return refuse(liveProvenance, "%s was built by job %s, which has not succeeded", cid, b.job)
	}
	if at < round {
		return refuse(liveRecency, "%s was built by job %s, and %s succeeded building it since", cid, b.job, strings.Join(jobs, ", "))
	}
	return nil
}

// harnessView is a harness as the kernel reads it: Live over its records, its asset
// store, and its jobs as JobService.Get answers them.
type harnessView struct{ h *harness }

func (v harnessView) live(ctx context.Context, d deployedResource) (string, error) {
	return Live(ctx, v.h.records, d.project, d.environment, d.resource)
}

func (v harnessView) held(cid string) ([]byte, bool) {
	v.h.assets.mu.Lock()
	defer v.h.assets.mu.Unlock()
	raw, ok := v.h.assets.stored[cid]
	return raw, ok
}

func (v harnessView) succeeded(id string) (bool, error) {
	job, err := v.h.job(id)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return job.GetStatus() == plmv1.JobStatus_JobStatusSuccess, nil
}
