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
// is the one a worker reads. It knows what each run was asked to build, the bytes it
// handed over and what it returned, reads a job's status as a caller does, the asset
// store's bytes by cid, and Live's answer, and decides nothing the records decide: no
// key, no fold, no ordering of rows.
//
//   - settled: Get reports an attempt a success only when its run returned nil, and
//     a failure only when it did not;
//   - held: an answer names bytes the asset store holds, which a run built;
//   - identity: those bytes were built for the project, environment and resource
//     asked about, never another's;
//   - provenance: the attempt that built them succeeded;
//   - recency: no attempt that built that resource succeeded after it did;
//   - presence: a resource is answered once an attempt building it succeeded, and is
//     NotFound until then.
//
// A success is an attempt whose run returned nil and which Get reports a success:
// the run's return is the ground truth, Get's report the answer checked against it.
type liveKernel struct {
	mu          sync.Mutex
	universe    []deployedResource
	runs        map[string]builtRun
	returnedNil map[jobAttempt]bool
	succeeded   map[jobAttempt]int
	round       int
}

// deployedResource is one resource of one deployment, what Live is asked about.
type deployedResource struct {
	project, environment, resource string
}

func (d deployedResource) String() string {
	return d.project + "/" + d.environment + "/" + d.resource
}

// jobAttempt is one run of a job: a retried job runs again, at its next attempt, and
// what one attempt built is not what another did.
type jobAttempt struct {
	job     string
	attempt uint32
}

func (a jobAttempt) String() string {
	return fmt.Sprintf("job %s attempt %d", a.job, a.attempt)
}

// builtRun is what one attempt was asked to build for one resource: the content it
// hands over names it, so the bytes behind a cid say which attempt made them.
type builtRun struct {
	resource deployedResource
	by       jobAttempt
}

func (b builtRun) content() string {
	return "built " + b.resource.String() + " in " + b.by.String()
}

// jobReport is a job as Get answers it: the attempt it is at and its status.
type jobReport struct {
	attempt uint32
	status  plmv1.JobStatus
}

// liveView is what the kernel reads.
type liveView interface {
	live(ctx context.Context, d deployedResource) (string, error)
	held(cid string) ([]byte, bool)
	report(id string) (jobReport, error)
}

type liveRule string

const (
	liveSettled    liveRule = "settled"
	liveHeld       liveRule = "held"
	liveIdentity   liveRule = "identity"
	liveProvenance liveRule = "provenance"
	liveRecency    liveRule = "recency"
	livePresence   liveRule = "presence"
)

// liveViolation is one broken promise: which, about which resource or job, and what
// was found.
type liveViolation struct {
	rule   liveRule
	about  string
	detail string
}

func (v liveViolation) String() string {
	return string(v.rule) + ": " + v.about + ": " + v.detail
}

// newLiveKernel asks about every resource of every environment of every project
// named, built or not.
func newLiveKernel(projects, environments, resources []string) *liveKernel {
	k := &liveKernel{runs: map[string]builtRun{}, returnedNil: map[jobAttempt]bool{}, succeeded: map[jobAttempt]int{}}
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
		resource: deployedResource{project: w.ProjectID, environment: w.Environment, resource: resource},
		by:       jobAttempt{job: w.JobID, attempt: w.Attempt},
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.runs[b.content()] = b
	return b.content()
}

// returned is the run asked by w returning err, which it passes on. It is recorded
// before the run's return reaches the builder, so before any settle of it.
func (k *liveKernel) returned(w run.Work, err error) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.returnedNil[jobAttempt{job: w.JobID, attempt: w.Attempt}] = err == nil
	return err
}

// observe is one round: what Get reports of every job a run returned for, then
// every resource's answer against the successes.
func (k *liveKernel) observe(ctx context.Context, v liveView) ([]liveViolation, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.round++

	var jobs []string
	for a := range k.returnedNil {
		if !slices.Contains(jobs, a.job) {
			jobs = append(jobs, a.job)
		}
	}
	slices.Sort(jobs)

	var out []liveViolation
	for _, job := range jobs {
		refused, err := k.settle(v, job)
		if err != nil {
			return nil, err
		}
		out = append(out, refused...)
	}
	for _, d := range k.universe {
		refused, err := k.check(ctx, v, d)
		if err != nil {
			return nil, err
		}
		out = append(out, refused...)
	}
	return out, nil
}

// settle reads what Get reports of job against what its run returned, and records
// an attempt both call a success as succeeded this round.
func (k *liveKernel) settle(v liveView, job string) ([]liveViolation, error) {
	r, err := v.report(job)
	if err != nil {
		return nil, err
	}
	a := jobAttempt{job: job, attempt: r.attempt}
	refuse := func(format string, args ...any) []liveViolation {
		return []liveViolation{{rule: liveSettled, about: "job " + job, detail: fmt.Sprintf(format, args...)}}
	}
	ok, ran := k.returnedNil[a]
	switch r.status {
	case plmv1.JobStatus_JobStatusSuccess:
		if !ran {
			return refuse("Get reports attempt %d a success, and no run of it returned", r.attempt), nil
		}
		if !ok {
			return refuse("Get reports attempt %d a success, and its run returned an error", r.attempt), nil
		}
		if _, seen := k.succeeded[a]; !seen {
			k.succeeded[a] = k.round
		}
	case plmv1.JobStatus_JobStatusFailed:
		if ran && ok {
			return refuse("Get reports attempt %d failed, and its run returned nil", r.attempt), nil
		}
	}
	return nil, nil
}

// newest is the round the last attempt building d succeeded in, and the attempts that
// did.
func (k *liveKernel) newest(d deployedResource) (int, []string) {
	round, by := 0, []string{}
	for _, b := range k.runs {
		at, ok := k.succeeded[b.by]
		if !ok || b.resource != d {
			continue
		}
		switch {
		case at > round:
			round, by = at, []string{b.by.String()}
		case at == round:
			by = append(by, b.by.String())
		}
	}
	slices.Sort(by)
	return round, by
}

func (k *liveKernel) check(ctx context.Context, v liveView, d deployedResource) ([]liveViolation, error) {
	refuse := func(rule liveRule, format string, args ...any) []liveViolation {
		return []liveViolation{{rule: rule, about: d.String(), detail: fmt.Sprintf(format, args...)}}
	}
	round, by := k.newest(d)

	cid, err := v.live(ctx, d)
	if connect.CodeOf(err) == connect.CodeNotFound {
		if round > 0 {
			return refuse(livePresence, "nothing answered, and %s succeeded building it", strings.Join(by, ", ")), nil
		}
		return nil, nil
	}
	if err != nil {
		return refuse(livePresence, "the answer failed: %v", err), nil
	}

	raw, ok := v.held(cid)
	if !ok {
		return refuse(liveHeld, "%s is held by no asset store", cid), nil
	}
	b, ok := k.runs[string(raw)]
	if !ok {
		return refuse(liveHeld, "%s holds bytes no run built", cid), nil
	}
	if b.resource != d {
		return refuse(liveIdentity, "%s was built for %s, by %s", cid, b.resource, b.by), nil
	}
	at, ok := k.succeeded[b.by]
	if !ok {
		// Get was read before Live: the attempt may have succeeded between the two.
		refused, err := k.settle(v, b.by.job)
		if err != nil || len(refused) > 0 {
			return refused, err
		}
		if at, ok = k.succeeded[b.by]; !ok {
			return refuse(liveProvenance, "%s was built by %s, which has not succeeded", cid, b.by), nil
		}
	}
	if at < round {
		return refuse(liveRecency, "%s was built by %s, and %s succeeded building it since", cid, b.by, strings.Join(by, ", ")), nil
	}
	return nil, nil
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

func (v harnessView) report(id string) (jobReport, error) {
	job, err := v.h.job(id)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return jobReport{}, nil
	}
	if err != nil {
		return jobReport{}, err
	}
	return jobReport{attempt: uint32(job.GetAttempt()), status: job.GetStatus()}, nil
}
