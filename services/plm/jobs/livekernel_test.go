package jobs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// liveKernel rechecks what a deployment's resource runs: the cid manifests answers,
// which is the one a worker reads. It knows which project each pushed job was queued
// for, what each run was asked to build, the bytes it handed over and what it
// returned, reads a job's status as a caller does, the asset store's bytes by cid, and
// manifests' answer, and decides nothing the records or manifests decide: no key, no
// fold, no ordering of rows.
//
//   - owner: a push queues one job for each project linking its repository, a plan's
//     children are its project's, and every run builds for its job's project;
//   - settled: Get reports an attempt a success only when a delivery of it returned
//     nil and the test failed nothing after, and a failure only when one did not, or
//     none returned;
//   - held: an answer names bytes the asset store holds, which a run built;
//   - identity: those bytes were built for the project, environment and resource
//     asked about, never another's;
//   - provenance: the attempt that built them succeeded;
//   - recency: no attempt that built that resource returned and succeeded after it did;
//   - presence: a resource is answered once an attempt building it succeeded, and is
//     not built until then.
//
// Runs are taken to settle in the order they returned, as the harness steps them one
// at a time.
type liveKernel struct {
	mu         sync.Mutex
	universe   []deployedResource
	owner      map[string]string
	refused    []liveViolation
	runs       map[string]builtRun
	deliveries map[jobAttempt][]delivery
	succeeded  map[jobAttempt]bool
	failed     map[jobAttempt]bool
	current    map[string]uint32
	returns    int
}

type deployedResource struct {
	project, environment, resource string
}

func (d deployedResource) String() string {
	return d.project + "/" + d.environment + "/" + d.resource
}

// jobAttempt is one run of a job: what one attempt built is not what another did.
type jobAttempt struct {
	job     string
	attempt uint32
}

func (a jobAttempt) String() string {
	return fmt.Sprintf("job %s attempt %d", a.job, a.attempt)
}

func attemptsOf(as []jobAttempt) string {
	names := make([]string, len(as))
	for i, a := range as {
		names[i] = a.String()
	}
	return strings.Join(names, ", ")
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

// delivery is one run of an attempt returning; a redelivered attempt runs again. ok
// is a nil return the test failed nothing after, and order its place among returns.
type delivery struct {
	project string
	order   int
	ok      bool
}

type jobReport struct {
	attempt  uint32
	status   plmv1.JobStatus
	children []string
}

type liveView interface {
	live(ctx context.Context, d deployedResource) (string, error)
	held(cid string) ([]byte, bool)
	report(id string) (jobReport, error)
}

type liveRule string

const (
	liveOwner      liveRule = "owner"
	liveSettled    liveRule = "settled"
	liveHeld       liveRule = "held"
	liveIdentity   liveRule = "identity"
	liveProvenance liveRule = "provenance"
	liveRecency    liveRule = "recency"
	livePresence   liveRule = "presence"
)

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
	k := &liveKernel{
		owner:      map[string]string{},
		runs:       map[string]builtRun{},
		deliveries: map[jobAttempt][]delivery{},
		succeeded:  map[jobAttempt]bool{},
		failed:     map[jobAttempt]bool{},
		current:    map[string]uint32{},
	}
	for _, p := range projects {
		for _, e := range environments {
			for _, r := range resources {
				k.universe = append(k.universe, deployedResource{project: p, environment: e, resource: r})
			}
		}
	}
	return k
}

// pushed is a push of a repository the projects linked link, which Enqueue answered
// with queued.
func (k *liveKernel) pushed(linked []string, queued []*plmv1.QueuedJob) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var projects []string
	for _, job := range queued {
		projects = append(projects, job.GetProjectId())
		k.owner[job.GetId()] = job.GetProjectId()
	}
	slices.Sort(projects)
	want := slices.Sorted(slices.Values(linked))
	if !slices.Equal(projects, want) {
		k.refused = append(k.refused, liveViolation{
			rule: liveOwner, about: "push", detail: fmt.Sprintf("it queued jobs for %v, and %v link the repository", projects, want),
		})
	}
}

// built is a run asked by w handing over resource: the content it hands over.
func (k *liveKernel) built(w builderclient.Work, resource string) string {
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
func (k *liveKernel) returned(w builderclient.Work, err error) error {
	k.delivered(w, err == nil)
	return err
}

// failedAfterReturn is the run asked by w returning nil, and the test failing its job
// after.
func (k *liveKernel) failedAfterReturn(w builderclient.Work) {
	k.delivered(w, false)
}

func (k *liveKernel) delivered(w builderclient.Work, ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.returns++
	a := jobAttempt{job: w.JobID, attempt: w.Attempt}
	k.deliveries[a] = append(k.deliveries[a], delivery{project: w.ProjectID, order: k.returns, ok: ok})
}

// observe is one round: what Get reports of every job a run returned for, whose
// project each run built for, then every resource's answer against the successes.
func (k *liveKernel) observe(ctx context.Context, v liveView) ([]liveViolation, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	var jobs []string
	for a := range k.deliveries {
		if !slices.Contains(jobs, a.job) {
			jobs = append(jobs, a.job)
		}
	}
	slices.Sort(jobs)

	out := slices.Clone(k.refused)
	for _, job := range jobs {
		refused, err := k.settle(v, job)
		if err != nil {
			return nil, err
		}
		out = append(out, refused...)
	}
	out = append(out, k.attributed()...)
	for _, d := range k.universe {
		refused, err := k.check(ctx, v, d)
		if err != nil {
			return nil, err
		}
		out = append(out, refused...)
	}
	return out, nil
}

// attributed refuses a run that built for another project than its job was queued
// for; a job whose project the kernel was never told is not checked.
func (k *liveKernel) attributed() []liveViolation {
	var out []liveViolation
	for a, ds := range k.deliveries {
		owner, known := k.owner[a.job]
		if !known {
			continue
		}
		for _, d := range ds {
			if d.project != owner {
				out = append(out, liveViolation{
					rule: liveOwner, about: "job " + a.job, detail: fmt.Sprintf("%s built for %s, and was queued for %s", a, d.project, owner),
				})
			}
		}
	}
	slices.SortFunc(out, func(x, y liveViolation) int { return cmp.Compare(x.String(), y.String()) })
	return out
}

// settle reads what Get reports of job against what its deliveries returned, and
// records an attempt both call a success.
func (k *liveKernel) settle(v liveView, job string) ([]liveViolation, error) {
	r, err := v.report(job)
	if err != nil {
		return nil, err
	}
	if owner, known := k.owner[job]; known {
		for _, child := range r.children {
			k.owner[child] = owner
		}
	}
	a := jobAttempt{job: job, attempt: r.attempt}
	k.current[job] = r.attempt
	refuse := func(format string, args ...any) []liveViolation {
		return []liveViolation{{rule: liveSettled, about: "job " + job, detail: fmt.Sprintf(format, args...)}}
	}
	ds := k.deliveries[a]
	ok := slices.ContainsFunc(ds, func(d delivery) bool { return d.ok })
	notOK := slices.ContainsFunc(ds, func(d delivery) bool { return !d.ok })
	switch r.status {
	case plmv1.JobStatus_JobStatusSuccess:
		if len(ds) == 0 {
			return refuse("Get reports attempt %d a success, and no run of it returned", r.attempt), nil
		}
		if !ok {
			return refuse("Get reports attempt %d a success, and every run of it returned an error or was failed after", r.attempt), nil
		}
		k.succeeded[a] = true
	case plmv1.JobStatus_JobStatusFailed:
		if ok && !notOK {
			return refuse("Get reports attempt %d failed, and every run of it returned nil", r.attempt), nil
		}
		k.failed[a] = true
	}
	return nil, nil
}

// unsucceeded says a is known not to have succeeded. Get reports only a job's current
// attempt, so one the job has moved past, whose settle the kernel never saw and a run
// of which returned nil, may have succeeded: that is not known.
func (k *liveKernel) unsucceeded(a jobAttempt) bool {
	returnedNil := slices.ContainsFunc(k.deliveries[a], func(d delivery) bool { return d.ok })
	return k.failed[a] || k.current[a.job] <= a.attempt || !returnedNil
}

// building is the attempts known to have succeeded building d.
func (k *liveKernel) building(d deployedResource) []jobAttempt {
	var out []jobAttempt
	for _, b := range k.runs {
		if b.resource == d && k.succeeded[b.by] {
			out = append(out, b.by)
		}
	}
	slices.SortFunc(out, func(x, y jobAttempt) int { return cmp.Compare(x.String(), y.String()) })
	return out
}

// span is the first and the last return of a's deliveries a success may have settled
// from: a redelivered attempt's settle is any of them.
func (k *liveKernel) span(a jobAttempt) (first, last int) {
	for _, d := range k.deliveries[a] {
		if !d.ok {
			continue
		}
		if first == 0 || d.order < first {
			first = d.order
		}
		last = max(last, d.order)
	}
	return first, last
}

func (k *liveKernel) check(ctx context.Context, v liveView, d deployedResource) ([]liveViolation, error) {
	refuse := func(rule liveRule, format string, args ...any) []liveViolation {
		return []liveViolation{{rule: rule, about: d.String(), detail: fmt.Sprintf(format, args...)}}
	}
	before := k.building(d)

	cid, err := v.live(ctx, d)
	if errors.Is(err, manifests.ErrNotBuilt) {
		if len(before) > 0 {
			return refuse(livePresence, "nothing answered, and %s succeeded building it", attemptsOf(before)), nil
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
	if !k.succeeded[b.by] {
		// Get was read before manifests: the attempt may have succeeded between the two.
		refused, err := k.settle(v, b.by.job)
		if err != nil || len(refused) > 0 {
			return refused, err
		}
		if !k.succeeded[b.by] && k.unsucceeded(b.by) {
			return refuse(liveProvenance, "%s was built by %s, which has not succeeded", cid, b.by), nil
		}
	}
	_, answered := k.span(b.by)
	var since []jobAttempt
	for _, a := range before {
		if first, _ := k.span(a); first > answered {
			since = append(since, a)
		}
	}
	if len(since) > 0 {
		return refuse(liveRecency, "%s was built by %s, and %s returned and succeeded building it since", cid, b.by, attemptsOf(since)), nil
	}
	return nil, nil
}

// harnessView is a harness as the kernel reads it: manifests on its network, its
// asset store, and its jobs as JobService.Get answers them.
type harnessView struct{ h *harness }

func (v harnessView) live(_ context.Context, d deployedResource) (string, error) {
	return v.h.built(d.project, d.environment, d.resource)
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
	return jobReport{attempt: uint32(job.GetAttempt()), status: job.GetStatus(), children: job.GetChildren()}, nil
}
