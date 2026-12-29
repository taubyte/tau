package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

// secondProject links testRepo too, so both projects build the same resource ids.
const secondProject = "project-b"

var (
	liveEnvironments = []string{testEnvironment, "preview"}
	liveResources    = []string{homeID, apiID, sharedID}
)

// A REPOSITORY TWO PROJECTS LINK has the same resource ids in both, so what tells
// one project's build from the other's is the project alone. Each push builds some
// of its resources and sometimes fails, each failed job is retried, building its own
// pick of resources again, and after every step the kernel rechecks every resource
// of every environment of both projects, and of a project nothing built; then
// retention runs, and one more push.
func TestWhatADeploymentRunsIsItsOwnNewestSuccess(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3} {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) { livePopulation(t, seed) })
	}
}

func livePopulation(t *testing.T, seed uint64) {
	h := newHarness(t)
	h.repos.Link(secondProject, testRepo)
	h.runs(t, testProject, liveEnvironments...)
	h.runs(t, secondProject, liveEnvironments...)
	k := newLiveKernel([]string{testProject, secondProject, "project-unbuilt"}, liveEnvironments, liveResources)

	h.builder.plan = func(_ context.Context, w builderclient.Work, _ io.Writer) ([]string, error) {
		return liveEnvironments, k.returned(w, nil)
	}
	rng := rand.New(rand.NewPCG(seed, 0))
	build := func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		for _, resource := range liveResources {
			if rng.IntN(3) == 0 {
				continue
			}
			if err := out.Asset(ctx, resource, registry.Limits{}, strings.NewReader(k.built(w, resource))); err != nil {
				return err
			}
		}
		if rng.IntN(4) == 0 {
			return errors.New("the toolchain fell over")
		}
		return nil
	}
	var failed []string
	retries := 0
	h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		err := k.returned(w, build(ctx, w, out))
		if err != nil {
			failed = append(failed, w.JobID)
		}
		return err
	}

	view := harnessView{h}
	observe := func(when string) {
		t.Helper()
		violations, err := k.observe(t.Context(), view)
		require.NoError(t, err)
		require.Empty(t, violations, "the kernel refuses what runs, %s", when)
	}
	// drained steps until nothing is left to run, observing after each step, and is
	// how many steps worked and whether the network carried every run. A run it lost
	// leaves its job claimed until the claim lapses, and is run again. The count
	// starts once the network is whole: a cut made before it would hold a run up
	// without a fault of its own.
	drained := func(when string) (int, bool) {
		t.Helper()
		h.whole(t)
		faults := h.net.faulted()
		steps := 0
		for {
			for h.mustStep(t) {
				steps++
				observe(fmt.Sprintf("%s, step %d", when, steps))
			}
			if _, claimed := depthOf(t, h.work); claimed == 0 {
				return steps, faults == h.net.faulted()
			}
			require.NotEqual(t, faults, h.net.faulted(), "%s: a job is left claimed on a network that carried its runs intact", when)
			h.lapsed(t)
		}
	}
	push := func(n int) {
		t.Helper()
		h.clock.advance(time.Second)
		queued, err := rpctest.Again(t, func() ([]*plmv1.QueuedJob, error) {
			return h.enqueue(t.Context(), &plmv1.PushEvent{
				RepositoryKey: testRepo, Ref: testRef, CommitSha: fmt.Sprintf("%040x", seed<<32|uint64(n)),
			})
		})
		require.NoError(t, err)
		require.Len(t, queued, 2)
		k.pushed([]string{testProject, secondProject}, queued)
		if steps, carried := drained(fmt.Sprintf("push %d", n)); carried {
			require.Equal(t, 2+2*len(liveEnvironments), steps, "each project's plan, then a build of each environment")
		}

		// Each retry settles at an instant of its own, so no two successes of one
		// resource share one. A run that failed and that the network lost was run
		// again, and the job is what that run left it.
		var retried []string
		for _, id := range failed {
			if !slices.Contains(retried, id) && h.status(t, id) == plmv1.JobStatus_JobStatusFailed {
				retried = append(retried, id)
			}
		}
		failed = nil
		for _, id := range retried {
			h.clock.advance(time.Second)
			require.NoError(t, h.retry(id))
			if steps, carried := drained(fmt.Sprintf("push %d, retry of %s", n, id)); carried {
				require.Equal(t, 1, steps, "the retried job's next attempt")
			}
			retries++
		}
	}

	for n := range 6 {
		push(n)
	}
	h.pastRetention()
	require.NoError(t, h.reconcile())
	observe("past retention")
	failed = nil // retention dropped the jobs whose retry failed too
	push(6)
	builds := 0
	for _, b := range k.runs {
		if k.succeeded[b.by] {
			builds++
		}
	}
	require.NotZero(t, builds, "no build succeeded, so nothing was rechecked")
	require.NotZero(t, retries, "no job was retried, so no attempt but the first was rechecked")
	for a := range k.deliveries {
		require.Contains(t, k.owner, a.job, "%s's project was never told the kernel, so its owner was not rechecked", a)
	}
}

// A PLAN NAMING AN ENVIRONMENT WITH NO NAME returned nil, and plm failed its job
// after, as it queues nothing for it: a run's return is not all that decides its
// job.
func TestTheLiveKernelPassesAJobFailedAfterItsRunReturned(t *testing.T) {
	h := newHarness(t)
	k := newLiveKernel([]string{testProject}, []string{testEnvironment}, liveResources)
	h.builder.plan = func(_ context.Context, w builderclient.Work, _ io.Writer) ([]string, error) {
		k.failedAfterReturn(w)
		return []string{""}, nil
	}
	queued, err := rpctest.Again(t, func() ([]*plmv1.QueuedJob, error) {
		return h.enqueue(t.Context(), &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
	})
	require.NoError(t, err)
	k.pushed([]string{testProject}, queued)
	h.ran(t, queued[0].GetId())
	job, err := h.job(queued[0].GetId())
	require.NoError(t, err)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, job.GetStatus())

	violations, err := k.observe(t.Context(), harnessView{h})
	require.NoError(t, err)
	require.Empty(t, violations)
}

// ANOTHER PROJECT'S BUILD, kept under this project's name, is refused once the
// registry answers it: the registry is told wrong here, not the code, and the kernel
// sees it the same.
func TestTheLiveKernelRefusesAnotherProjectsBuildInTheRegistry(t *testing.T) {
	h := newHarness(t)
	h.repos.Link(secondProject, testRepo)
	h.runs(t, testProject, testEnvironment)
	h.runs(t, secondProject, testEnvironment)
	const resource = homeID
	k := newLiveKernel([]string{testProject, secondProject}, []string{testEnvironment}, []string{resource})
	h.builder.run = func(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
		return k.returned(w, out.Asset(ctx, resource, registry.Limits{}, strings.NewReader(k.built(w, resource))))
	}
	_, err := rpctest.Again(t, func() ([]*plmv1.QueuedJob, error) {
		return h.enqueue(t.Context(), &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
	})
	require.NoError(t, err)
	h.drained(t)
	violations, err := k.observe(t.Context(), harnessView{h})
	require.NoError(t, err)
	require.Empty(t, violations)

	h.assets.mu.Lock()
	h.assets.kept[registry.Identity{Project: testProject, Environment: testEnvironment, Resource: resource, Commit: testCommit}] =
		h.assets.kept[registry.Identity{Project: secondProject, Environment: testEnvironment, Resource: resource, Commit: testCommit}]
	h.assets.mu.Unlock()

	violations, err = k.observe(t.Context(), harnessView{h})
	require.NoError(t, err)
	require.Equal(t, map[string]liveRule{testProject + "/" + testEnvironment + "/" + resource: liveIdentity}, rulesOf(violations))
}

// staticView is a state the kernel is shown: what each resource runs, what the asset
// store holds, and what Get reports of each job.
type staticView struct {
	answers map[deployedResource]pin
	stored  map[string][]byte
	reports map[string]jobReport
}

func newStaticView() *staticView {
	return &staticView{answers: map[deployedResource]pin{}, stored: map[string][]byte{}, reports: map[string]jobReport{}}
}

func (v *staticView) reported(job string, attempt uint32, status plmv1.JobStatus) {
	v.reports[job] = jobReport{attempt: attempt, status: status}
}

func (v *staticView) succeed(job string) {
	v.reported(job, 1, plmv1.JobStatus_JobStatusSuccess)
}

func (v *staticView) live(_ context.Context, d deployedResource) (pin, error) {
	p, ok := v.answers[d]
	if !ok {
		return pin{}, errNotBuilt
	}
	return p, nil
}

func (v *staticView) held(cid string) ([]byte, bool) {
	raw, ok := v.stored[cid]
	return raw, ok
}

func (v *staticView) report(id string) (jobReport, error) { return v.reports[id], nil }

// settlingView is a state in which a job settles between the kernel's read of Get and
// its read of manifests: manifests' answer is read after the job succeeded.
type settlingView struct {
	*staticView
	settles string
}

func (v settlingView) live(ctx context.Context, d deployedResource) (pin, error) {
	v.succeed(v.settles)
	return v.staticView.live(ctx, d)
}

// keep is content in the asset store, and the name it is kept under: any name will
// do, since the kernel reads the bytes behind it and never derives one.
func (v *staticView) keep(content string) string {
	cid := fmt.Sprintf("cid-%d", len(v.stored))
	v.stored[cid] = []byte(content)
	return cid
}

// liveCase is a kernel over one resource of projects a and b, and a state to show it.
type liveCase struct {
	k    *liveKernel
	view *staticView
}

func newLiveCase() liveCase {
	return liveCase{k: newLiveKernel([]string{"a", "b"}, []string{"prod"}, []string{"home"}), view: newStaticView()}
}

func homeOf(project string) deployedResource {
	return deployedResource{project: project, environment: "prod", resource: "home"}
}

// commitOf is the commit job builds: each job is a push of its own, and its attempts
// build the same commit.
func commitOf(job string) string { return "commit of " + job }

// ran is job's first attempt building project's resource and returning nil, its
// bytes kept, and what runs them.
func (c liveCase) ran(project, job string) pin {
	return c.attempted(project, job, 1, nil)
}

// attempted is job's attempt building project's resource and returning err, its
// bytes kept, and what runs them.
func (c liveCase) attempted(project, job string, attempt uint32, err error) pin {
	return c.attemptedAt(project, "prod", job, commitOf(job), attempt, err)
}

func (c liveCase) attemptedAt(project, environment, job, commit string, attempt uint32, err error) pin {
	w := builderclient.Work{ProjectID: project, Environment: environment, JobID: job, Attempt: attempt, CommitSHA: commit}
	cid := c.view.keep(c.k.built(w, "home"))
	c.k.returned(w, err)
	return pin{commit: w.CommitSHA, cid: cid}
}

// handedNothing is job's attempt building nothing and returning err.
func (c liveCase) handedNothing(project, job string, attempt uint32, err error) {
	c.k.returned(builderclient.Work{ProjectID: project, Environment: "prod", JobID: job, Attempt: attempt, CommitSHA: commitOf(job)}, err)
}

func (c liveCase) rules(t *testing.T) map[string]liveRule {
	t.Helper()
	return c.rulesOver(t, c.view)
}

func (c liveCase) rulesOver(t *testing.T, v liveView) map[string]liveRule {
	t.Helper()
	violations, err := c.k.observe(t.Context(), v)
	require.NoError(t, err)
	return rulesOf(violations)
}

func rulesOf(violations []liveViolation) map[string]liveRule {
	out := map[string]liveRule{}
	for _, v := range violations {
		out[v.about] = v.rule
	}
	return out
}

func TestTheLiveKernelPassesWhatRunsTheNewestSuccessOfItsOwn(t *testing.T) {
	c := newLiveCase()
	first := c.ran("a", "job-1")
	c.view.succeed("job-1")
	c.view.answers[homeOf("a")] = first
	require.Empty(t, c.rules(t))

	second := c.ran("a", "job-2")
	c.view.succeed("job-2")
	c.view.answers[homeOf("a")] = second
	require.Empty(t, c.rules(t))
}

// A JOB SETTLING BETWEEN THE READS of Get and of manifests is answered by the time
// manifests is read: the kernel asks Get once more before refusing its build.
func TestTheLiveKernelPassesASuccessSettledBetweenItsReads(t *testing.T) {
	c := newLiveCase()
	c.view.answers[homeOf("a")] = c.ran("a", "job-1")
	require.Empty(t, c.rulesOver(t, settlingView{staticView: c.view, settles: "job-1"}))
	require.Empty(t, c.rules(t), "and the success stays recorded")
}

// A REDELIVERED ATTEMPT ran twice, and its job settles from whichever run settled
// first: a success if one returned nil, a failure if one did not.
func TestTheLiveKernelPassesARedeliveredAttemptSettledEitherWay(t *testing.T) {
	fell := errors.New("the toolchain fell over")
	for _, returns := range [][]error{{nil, fell}, {fell, nil}} {
		for _, status := range []plmv1.JobStatus{plmv1.JobStatus_JobStatusSuccess, plmv1.JobStatus_JobStatusFailed} {
			c := newLiveCase()
			var ran pin
			for _, err := range returns {
				ran = c.attempted("a", "job-1", 1, err)
			}
			c.view.reported("job-1", 1, status)
			if status == plmv1.JobStatus_JobStatusSuccess {
				c.view.answers[homeOf("a")] = ran
			}
			require.Empty(t, c.rules(t), "runs returning %v, Get reporting %s", returns, status)
		}
	}
}

// A REDELIVERED ATTEMPT returning again after a newer attempt did may have settled
// from either run, so either may be the newer success.
func TestTheLiveKernelPassesARedeliveredAttemptReturningAfterANewerOne(t *testing.T) {
	c := newLiveCase()
	first := c.ran("a", "job-1")
	c.ran("a", "job-2")
	c.ran("a", "job-1")
	c.view.succeed("job-1")
	c.view.succeed("job-2")
	c.view.answers[homeOf("a")] = first
	require.Empty(t, c.rules(t))
}

// EACH ENVIRONMENT RUNS ITS OWN BUILD of the commit pinned: the project, the
// environment, the resource and the commit name an artifact, so another environment's
// build of that commit is another artifact.
func TestTheLiveKernelRefusesAnotherEnvironmentsBuildOfTheCommitPinned(t *testing.T) {
	c := liveCase{k: newLiveKernel([]string{"a"}, []string{"prod", "preview"}, []string{"home"}), view: newStaticView()}
	prod := c.attemptedAt("a", "prod", "job-1", "c0ffee", 1, nil)
	preview := c.attemptedAt("a", "preview", "job-2", "c0ffee", 1, nil)
	c.view.succeed("job-1")
	c.view.succeed("job-2")
	c.view.answers[homeOf("a")] = prod
	c.view.answers[deployedResource{project: "a", environment: "preview", resource: "home"}] = preview
	require.Empty(t, c.rules(t))

	c.view.answers[homeOf("a")] = preview
	require.Equal(t, map[string]liveRule{"a/prod/home": liveIdentity}, c.rules(t))
}

func TestTheLiveKernelRefusesAnotherCommitsBuild(t *testing.T) {
	c := newLiveCase()
	first := c.ran("a", "job-1")
	second := c.ran("a", "job-2")
	c.view.succeed("job-1")
	c.view.succeed("job-2")
	c.view.answers[homeOf("a")] = pin{commit: second.commit, cid: first.cid}
	require.Equal(t, map[string]liveRule{"a/prod/home": liveIdentity}, c.rules(t))
}

// A COMMIT NO RUN OF THIS ENVIRONMENT BUILT is not what it runs, even with the bytes
// of one that did at hand: those bytes are the other environment's artifact.
func TestTheLiveKernelRefusesACommitNothingBuiltHere(t *testing.T) {
	c := liveCase{k: newLiveKernel([]string{"a"}, []string{"prod", "preview"}, []string{"home"}), view: newStaticView()}
	preview := c.attemptedAt("a", "preview", "job-1", "c0ffee", 1, nil)
	c.view.succeed("job-1")
	c.view.answers[homeOf("a")] = preview
	c.view.answers[deployedResource{project: "a", environment: "preview", resource: "home"}] = preview
	require.Equal(t, map[string]liveRule{"a/prod/home": liveIdentity}, c.rules(t))
}

// A RETRIED JOB'S FAILED ATTEMPT handed over a build its next, successful, attempt did
// not: the job succeeded, and still built nothing the resource runs.
func TestTheLiveKernelPassesARetryThatBuiltLessThanItsFailedAttempt(t *testing.T) {
	c := newLiveCase()
	first := c.ran("a", "job-1")
	c.view.succeed("job-1")
	c.view.answers[homeOf("a")] = first
	require.Empty(t, c.rules(t))

	c.attempted("a", "job-2", 1, errors.New("the toolchain fell over"))
	c.view.reported("job-2", 1, plmv1.JobStatus_JobStatusFailed)
	require.Empty(t, c.rules(t))

	c.handedNothing("a", "job-2", 2, nil)
	c.view.reported("job-2", 2, plmv1.JobStatus_JobStatusSuccess)
	require.Empty(t, c.rules(t), "what job-1 built is still the newest success building it")

	delete(c.view.answers, homeOf("a"))
	c.view.answers[homeOf("b")] = c.ran("b", "job-3")
	c.view.succeed("job-3")
	require.Equal(t, map[string]liveRule{"a/prod/home": livePresence}, c.rules(t))
}

// A SUCCESS THE KERNEL NEVER SAW SETTLE, its job retried and failing since, is not
// known not to have succeeded: Get reports only the job's current attempt.
func TestTheLiveKernelPassesASuccessRetriedBeforeItWasSeen(t *testing.T) {
	c := newLiveCase()
	c.view.answers[homeOf("a")] = c.ran("a", "job-1")
	c.attempted("a", "job-1", 2, errors.New("the toolchain fell over"))
	c.view.reported("job-1", 2, plmv1.JobStatus_JobStatusFailed)
	require.Empty(t, c.rules(t))
}

func TestTheLiveKernelRefusesWhatAnAttemptItSawFailBuilt(t *testing.T) {
	c := newLiveCase()
	c.view.answers[homeOf("a")] = c.attempted("a", "job-1", 1, errors.New("the toolchain fell over"))
	c.view.reported("job-1", 1, plmv1.JobStatus_JobStatusFailed)
	require.Equal(t, map[string]liveRule{"a/prod/home": liveProvenance}, c.rules(t))
	c.handedNothing("a", "job-1", 2, errors.New("the toolchain fell over again"))
	c.view.reported("job-1", 2, plmv1.JobStatus_JobStatusFailed)
	require.Equal(t, map[string]liveRule{"a/prod/home": liveProvenance}, c.rules(t), "and stays refused once the job moved on")
}

func TestTheLiveKernelRefusesWhatAFailedAttemptOfASucceededJobBuilt(t *testing.T) {
	c := newLiveCase()
	c.view.answers[homeOf("a")] = c.attempted("a", "job-1", 1, errors.New("the toolchain fell over"))
	c.handedNothing("a", "job-1", 2, nil)
	c.view.reported("job-1", 2, plmv1.JobStatus_JobStatusSuccess)
	require.Equal(t, map[string]liveRule{"a/prod/home": liveProvenance}, c.rules(t))
}

// GET'S REPORT AND THE RUN'S RETURN DISAGREEING is a settle the records got wrong,
// whatever manifests answers.
func TestTheLiveKernelRefusesASuccessItsRunDidNotReturn(t *testing.T) {
	c := newLiveCase()
	c.attempted("a", "job-1", 1, errors.New("the toolchain fell over"))
	c.view.succeed("job-1")
	c.handedNothing("b", "job-2", 1, nil)
	c.view.reported("job-2", 2, plmv1.JobStatus_JobStatusSuccess)
	require.Equal(t, map[string]liveRule{"job job-1": liveSettled, "job job-2": liveSettled}, c.rules(t))
}

func TestTheLiveKernelRefusesAFailureItsRunDidNotReturn(t *testing.T) {
	c := newLiveCase()
	c.handedNothing("a", "job-1", 1, nil)
	c.handedNothing("a", "job-1", 1, nil)
	c.view.reported("job-1", 1, plmv1.JobStatus_JobStatusFailed)
	require.Equal(t, map[string]liveRule{"job job-1": liveSettled}, c.rules(t))
}

func TestTheLiveKernelRefusesASuccessEveryRunOfWhichWasFailedAfter(t *testing.T) {
	c := newLiveCase()
	c.k.failedAfterReturn(builderclient.Work{ProjectID: "a", Environment: "prod", JobID: "job-1", Attempt: 1})
	c.view.succeed("job-1")
	require.Equal(t, map[string]liveRule{"job job-1": liveSettled}, c.rules(t))
}

func TestTheLiveKernelRefusesAPushThatQueuedForTheWrongProjects(t *testing.T) {
	c := newLiveCase()
	c.k.pushed([]string{"a", "b"}, []*plmv1.QueuedJob{{Id: "plan-1", ProjectId: "a"}, {Id: "plan-2", ProjectId: "a"}})
	require.Equal(t, map[string]liveRule{"push": liveOwner}, c.rules(t))
}

// A PLAN'S CHILD building for the other project linking the repository is consistent
// everywhere the records look, and is still not what the push asked for.
func TestTheLiveKernelRefusesARunBuildingForAnotherProject(t *testing.T) {
	c := newLiveCase()
	c.k.pushed([]string{"a", "b"}, []*plmv1.QueuedJob{{Id: "plan-a", ProjectId: "a"}, {Id: "plan-b", ProjectId: "b"}})
	c.handedNothing("a", "plan-a", 1, nil)
	c.view.reports["plan-a"] = jobReport{attempt: 1, status: plmv1.JobStatus_JobStatusSuccess, children: []string{"job-1"}}
	c.view.answers[homeOf("b")] = c.ran("b", "job-1")
	c.view.succeed("job-1")
	require.Equal(t, map[string]liveRule{"job job-1": liveOwner}, c.rules(t))
}

func TestTheLiveKernelRefusesBytesNoStoreHolds(t *testing.T) {
	c := newLiveCase()
	c.view.answers[homeOf("a")] = pin{commit: commitOf("job-1"), cid: "cid-nowhere"}
	c.view.answers[homeOf("b")] = pin{commit: commitOf("job-2"), cid: c.view.keep("bytes no run built")}
	require.Equal(t, map[string]liveRule{"a/prod/home": liveHeld, "b/prod/home": liveHeld}, c.rules(t))
}

func TestTheLiveKernelRefusesAnotherProjectsBuild(t *testing.T) {
	c := newLiveCase()
	c.ran("a", "job-1")
	theirs := c.ran("b", "job-2")
	c.view.succeed("job-1")
	c.view.succeed("job-2")
	c.view.answers[homeOf("a")] = theirs
	c.view.answers[homeOf("b")] = theirs
	require.Equal(t, map[string]liveRule{"a/prod/home": liveIdentity}, c.rules(t))
}

func TestTheLiveKernelRefusesWhatAJobThatDidNotSucceedBuilt(t *testing.T) {
	c := newLiveCase()
	c.view.answers[homeOf("a")] = c.ran("a", "job-1")
	require.Equal(t, map[string]liveRule{"a/prod/home": liveProvenance}, c.rules(t))
}

func TestTheLiveKernelRefusesAnOlderSuccess(t *testing.T) {
	c := newLiveCase()
	first := c.ran("a", "job-1")
	c.view.succeed("job-1")
	c.view.answers[homeOf("a")] = first
	require.Empty(t, c.rules(t))

	c.ran("a", "job-2")
	c.view.succeed("job-2")
	require.Equal(t, map[string]liveRule{"a/prod/home": liveRecency}, c.rules(t))
}

// TWO SUCCESSES SEEN IN ONE ROUND are still ordered by when their runs returned.
func TestTheLiveKernelRefusesAnOlderSuccessSeenInTheSameRound(t *testing.T) {
	c := newLiveCase()
	first := c.ran("a", "job-1")
	c.ran("a", "job-2")
	c.view.succeed("job-1")
	c.view.succeed("job-2")
	c.view.answers[homeOf("a")] = first
	require.Equal(t, map[string]liveRule{"a/prod/home": liveRecency}, c.rules(t))
}

func TestTheLiveKernelRefusesASuccessNothingAnswers(t *testing.T) {
	c := newLiveCase()
	c.ran("a", "job-1")
	c.view.succeed("job-1")
	require.Equal(t, map[string]liveRule{"a/prod/home": livePresence}, c.rules(t))
}
