package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/plm/run"
)

// secondProject links testRepo too, so both projects build the same resource ids.
const secondProject = "project-b"

var (
	liveEnvironments = []string{testEnvironment, "preview"}
	liveResources    = []string{"website/home", "function/api", "library/shared"}
)

// A REPOSITORY TWO PROJECTS LINK has the same resource ids in both, so what tells
// one project's build from the other's is the project alone. Each push builds some
// of its resources and sometimes fails, and after every step the kernel rechecks
// every resource of every environment of both projects, and of a project nothing
// built; then retention runs, and one more push.
func TestWhatADeploymentRunsIsItsOwnNewestSuccess(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3} {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) { livePopulation(t, seed) })
	}
}

func livePopulation(t *testing.T, seed uint64) {
	h := newHarness(t)
	h.repos.Link(secondProject, testRepo)
	k := newLiveKernel([]string{testProject, secondProject, "project-unbuilt"}, liveEnvironments, liveResources)

	h.builder.plan = func(context.Context, run.Work, io.Writer) ([]string, error) {
		return liveEnvironments, nil
	}
	rng := rand.New(rand.NewPCG(seed, 0))
	h.builder.run = func(ctx context.Context, w run.Work, out run.Output) error {
		for _, resource := range liveResources {
			if rng.IntN(3) == 0 {
				continue
			}
			if err := out.Asset(ctx, resource, strings.NewReader(k.built(w, resource))); err != nil {
				return err
			}
		}
		if rng.IntN(4) == 0 {
			return errors.New("the toolchain fell over")
		}
		return nil
	}

	view := harnessView{h}
	observe := func(when string) {
		t.Helper()
		violations, err := k.observe(t.Context(), view)
		require.NoError(t, err)
		require.Empty(t, violations, "the kernel refuses what runs, %s", when)
	}
	push := func(n int) {
		t.Helper()
		h.clock.advance(time.Second)
		queued, err := h.enqueue(t.Context(), &plmv1.PushEvent{
			RepositoryKey: testRepo, Ref: testRef, CommitSha: fmt.Sprintf("%040x", seed<<32|uint64(n)),
		})
		require.NoError(t, err)
		require.Len(t, queued, 2)
		steps := 0
		for h.mustStep(t) {
			steps++
			observe(fmt.Sprintf("push %d, step %d", n, steps))
		}
		require.Equal(t, 2+2*len(liveEnvironments), steps, "each project's plan, then a build of each environment")
	}

	for n := range 6 {
		push(n)
	}
	h.pastRetention()
	require.NoError(t, h.reconcile())
	observe("past retention")
	push(6)
	require.NotEmpty(t, k.succeeded, "no build succeeded, so nothing was rechecked")
}

// A ROW A PROJECT NEVER WROTE, carrying another project's build, is refused once Live
// reads it: the store is broken here, not the code, and the kernel sees it the same.
func TestTheLiveKernelRefusesAnotherProjectsRow(t *testing.T) {
	h := newHarness(t)
	h.repos.Link(secondProject, testRepo)
	const resource = "website/home"
	k := newLiveKernel([]string{testProject, secondProject}, []string{testEnvironment}, []string{resource})
	h.builder.run = func(ctx context.Context, w run.Work, out run.Output) error {
		return out.Asset(ctx, resource, strings.NewReader(k.built(w, resource)))
	}
	_, err := h.enqueue(t.Context(), &plmv1.PushEvent{RepositoryKey: testRepo, Ref: testRef, CommitSha: testCommit})
	require.NoError(t, err)
	for h.mustStep(t) {
	}
	violations, err := k.observe(t.Context(), harnessView{h})
	require.NoError(t, err)
	require.Empty(t, violations)

	own, other := liveRows(testProject, testEnvironment, resource), liveRows(secondProject, testEnvironment, resource)
	for _, key := range h.records.keys(t, own) {
		h.records.drop(t, key)
	}
	for _, key := range h.records.keys(t, other) {
		raw, err := h.records.Get(t.Context(), key)
		require.NoError(t, err)
		h.records.put(t, own+strings.TrimPrefix(key, other), raw)
	}

	violations, err = k.observe(t.Context(), harnessView{h})
	require.NoError(t, err)
	require.Equal(t, map[string]liveRule{testProject + "/" + testEnvironment + "/" + resource: liveIdentity}, rulesOf(violations))
}

// staticView is a state the kernel is shown: what Live answers, what the asset store
// holds, and which jobs succeeded.
type staticView struct {
	answers map[deployedResource]string
	stored  map[string][]byte
	done    map[string]bool
}

func newStaticView() *staticView {
	return &staticView{answers: map[deployedResource]string{}, stored: map[string][]byte{}, done: map[string]bool{}}
}

func (v *staticView) live(_ context.Context, d deployedResource) (string, error) {
	cid, ok := v.answers[d]
	if !ok {
		return "", connect.NewError(connect.CodeNotFound, errors.New("nothing built"))
	}
	return cid, nil
}

func (v *staticView) held(cid string) ([]byte, bool) {
	raw, ok := v.stored[cid]
	return raw, ok
}

func (v *staticView) succeeded(id string) (bool, error) { return v.done[id], nil }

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

// ran is a run of job for project's resource, its bytes kept, and their cid.
func (c liveCase) ran(project, job string) string {
	return c.view.keep(c.k.built(run.Work{ProjectID: project, Environment: "prod", JobID: job}, "home"))
}

func (c liveCase) rules(t *testing.T) map[string]liveRule {
	t.Helper()
	violations, err := c.k.observe(t.Context(), c.view)
	require.NoError(t, err)
	return rulesOf(violations)
}

func rulesOf(violations []liveViolation) map[string]liveRule {
	out := map[string]liveRule{}
	for _, v := range violations {
		out[v.at.String()] = v.rule
	}
	return out
}

func TestTheLiveKernelPassesWhatRunsTheNewestSuccessOfItsOwn(t *testing.T) {
	c := newLiveCase()
	first := c.ran("a", "job-1")
	c.view.done["job-1"] = true
	c.view.answers[homeOf("a")] = first
	require.Empty(t, c.rules(t))

	second := c.ran("a", "job-2")
	c.view.done["job-2"] = true
	c.view.answers[homeOf("a")] = second
	require.Empty(t, c.rules(t))
}

func TestTheLiveKernelRefusesBytesNoStoreHolds(t *testing.T) {
	c := newLiveCase()
	c.view.answers[homeOf("a")] = "cid-nowhere"
	c.view.answers[homeOf("b")] = c.view.keep("bytes no run built")
	require.Equal(t, map[string]liveRule{"a/prod/home": liveHeld, "b/prod/home": liveHeld}, c.rules(t))
}

func TestTheLiveKernelRefusesAnotherProjectsBuild(t *testing.T) {
	c := newLiveCase()
	c.ran("a", "job-1")
	theirs := c.ran("b", "job-2")
	c.view.done["job-1"], c.view.done["job-2"] = true, true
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
	c.view.done["job-1"] = true
	c.view.answers[homeOf("a")] = first
	require.Empty(t, c.rules(t))

	c.ran("a", "job-2")
	c.view.done["job-2"] = true
	require.Equal(t, map[string]liveRule{"a/prod/home": liveRecency}, c.rules(t))
}

func TestTheLiveKernelRefusesASuccessNothingAnswers(t *testing.T) {
	c := newLiveCase()
	c.ran("a", "job-1")
	c.view.done["job-1"] = true
	require.Equal(t, map[string]liveRule{"a/prod/home": livePresence}, c.rules(t))
}
