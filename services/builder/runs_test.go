package builder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	"github.com/taubyte/tau/services/builder/livelog"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	registry "github.com/taubyte/tau/services/registry/client"
	storage "github.com/taubyte/tau/services/storage/client"
)

// says is a build that writes what it is told, then feeds environments as a plan or
// builds nothing as a build.
type says struct {
	lines        string
	environments []string
}

func (s says) Plan(_ context.Context, _ builderclient.Work, out io.Writer) ([]string, error) {
	io.WriteString(out, s.lines)
	return s.environments, nil
}

func (s says) Run(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
	io.WriteString(out, s.lines)
	return nil
}

// fails is a build that writes what it is told, then fails with err.
type fails struct {
	lines string
	err   error
}

func (f fails) Plan(_ context.Context, _ builderclient.Work, out io.Writer) ([]string, error) {
	io.WriteString(out, f.lines)
	return nil, f.err
}

func (f fails) Run(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
	io.WriteString(out, f.lines)
	return f.err
}

// panics is a build that panics.
type panics struct{}

func (panics) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) {
	panic("nil map write")
}

func (panics) Run(context.Context, builderclient.Work, builderclient.Output) error {
	panic("nil map write")
}

// keeps is a build that keeps one artifact, held to limits, an image's archive when
// tree says so.
type keeps struct {
	resource string
	content  io.Reader
	limits   registry.Limits
	tree     bool
}

func (keeps) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) { return nil, nil }

func (k keeps) Run(ctx context.Context, _ builderclient.Work, out builderclient.Output) error {
	if k.tree {
		return out.Tree(ctx, k.resource, k.limits, k.content)
	}
	return out.Asset(ctx, k.resource, k.limits, k.content)
}

// waits is a build that says it started, then waits for its context or its release.
type waits struct {
	started chan builderclient.Work
	release chan struct{}
}

func newWaits() waits {
	return waits{started: make(chan builderclient.Work, 1), release: make(chan struct{})}
}

func (w waits) Plan(ctx context.Context, work builderclient.Work, out io.Writer) ([]string, error) {
	return []string{"prod"}, w.Run(ctx, work, nil)
}

func (w waits) Run(ctx context.Context, work builderclient.Work, _ builderclient.Output) error {
	w.started <- work
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.release:
		return nil
	}
}

// keeper is a storage service and a registry that keep what they are handed, by its
// content.
type keeper struct {
	mu   sync.Mutex
	kept map[string][]byte
	meta map[string]map[string]string
	ids  map[string]registry.Identity
	err  error
	// none answers with no cid.
	none bool
	// trees is each cid kept as a tree.
	trees []string
	// limits is what each keep was held to, in order.
	limits []registry.Limits
}

func (k *keeper) Put(_ context.Context, _ storage.Address, _ string, o storage.Object, content io.Reader) (storage.Version, error) {
	cid, err := k.keep(content, o.Metadata, registry.Identity{})
	return storage.Version{Record: storage.VersionRecord{RootCID: cid}}, err
}

func (k *keeper) Keep(_ context.Context, id registry.Identity, limits registry.Limits, content io.Reader) (registry.Kept, error) {
	cid, err := k.keep(content, nil, id)
	if err != nil {
		return registry.Kept{}, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.limits = append(k.limits, limits)
	return registry.Kept{Artifact: registry.Artifact{Identity: id, CID: cid, Size: uint64(len(k.kept[cid]))}, Holders: 1}, nil
}

func (k *keeper) KeepTree(ctx context.Context, id registry.Identity, limits registry.Limits, archive io.Reader) (registry.Kept, error) {
	kept, err := k.Keep(ctx, id, limits, archive)
	if err == nil {
		k.mu.Lock()
		k.trees = append(k.trees, kept.CID)
		k.mu.Unlock()
	}
	return kept, err
}

func (k *keeper) keep(content io.Reader, meta map[string]string, id registry.Identity) (string, error) {
	b, err := io.ReadAll(content)
	if err != nil {
		return "", err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return "", k.err
	}
	if k.none {
		return "", nil
	}
	if k.kept == nil {
		k.kept, k.meta, k.ids = map[string][]byte{}, map[string]map[string]string{}, map[string]registry.Identity{}
	}
	cid := fmt.Sprintf("cid-%d", len(k.kept))
	k.kept[cid], k.meta[cid], k.ids[cid] = b, meta, id
	return cid, nil
}

// log is the messages of the log kept at cid, decompressed.
func (k *keeper) log(t *testing.T, cid string) ([]string, []plmv1.JobStatus) {
	t.Helper()
	k.mu.Lock()
	raw, ok := k.kept[cid]
	encoding := k.meta[cid]["encoding"]
	k.mu.Unlock()
	require.True(t, ok, "nothing was kept at %s", cid)
	require.Equal(t, builderclient.LogEncoding, encoding, "a log is kept compressed, and says how")
	plain, err := io.ReadAll(builderclient.Decompressed(io.NopCloser(bytes.NewReader(raw))))
	require.NoError(t, err)
	return eventsOf(t, builderclient.ReadLog(bytes.NewReader(plain), 0))
}

func eventsOf(t *testing.T, events *builderclient.LogReader) ([]string, []plmv1.JobStatus) {
	t.Helper()
	var (
		lines    []string
		statuses []plmv1.JobStatus
	)
	for {
		ev, err := events.Next()
		if errors.Is(err, io.EOF) {
			return lines, statuses
		}
		require.NoError(t, err)
		switch k := ev.GetKind().(type) {
		case *plmv1.Job_Event_Message:
			lines = append(lines, k.Message)
		case *plmv1.Job_Event_Status:
			statuses = append(statuses, k.Status)
		}
	}
}

// now is a clock that says the wall's time.
type now struct{}

func (now) Now() time.Time { return time.Now() }

func newTestRuns(t *testing.T, exec builderclient.Executor, assets Assets, logs Logs) *Runs {
	t.Helper()
	if logs.Dir == "" {
		logs.Dir = t.TempDir()
	}
	r, err := NewRuns(exec, assets, manifeststest.Memory(t), now{}, logs)
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })
	return r
}

// running is project's environment published as running something, which a code
// push pins its build in.
func running(t *testing.T, r *Runs, w builderclient.Work) {
	t.Helper()
	_, err := r.manifests.Publish(t.Context(), manifests.Publication{
		Project: w.ProjectID, Environment: w.Environment, Revision: 1, Compiled: []byte(w.Environment),
	})
	require.NoError(t, err)
}

func work(job, environment string) builderclient.Work {
	return builderclient.Work{JobID: job, RepositoryKey: "github.com/acme/app", Ref: "refs/heads/main",
		CommitSHA: strings.Repeat("c", 40), ProjectID: "QmProject", Attempt: 1, Environment: environment}
}

func sealing(job string, status plmv1.JobStatus) *builderv1.Sealing {
	return &builderv1.Sealing{Run: &builderv1.Run{JobId: job, Attempt: 1}, Status: status}
}

func TestRunsNeedSomethingToRunWithAndAClock(t *testing.T) {
	_, err := NewRuns(nil, nil, nil, now{}, Logs{})
	require.Error(t, err)
	_, err = NewRuns(says{}, nil, nil, nil, Logs{})
	require.Error(t, err)
	_, err = NewRuns(says{}, nil, nil, now{}, Logs{MaxBytes: -1})
	require.Error(t, err)
}

func TestAPlanSaysWhatItFeedsAndWhatItSaid(t *testing.T) {
	r := newTestRuns(t, says{lines: "main feeds prod\n", environments: []string{"prod"}}, &keeper{}, Logs{})
	planned, err := r.Plan(t.Context(), work("plan", ""))
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, planned.GetEnvironments())
	require.Equal(t, "main feeds prod\n", planned.GetSaid())
	require.Empty(t, planned.GetError())

	sealed, err := r.Seal(t.Context(), sealing("plan", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)
	require.Empty(t, sealed.GetLog(), "a plan keeps no log")
}

func TestAPlanThatSaysTooMuchIsCut(t *testing.T) {
	r := newTestRuns(t, says{lines: strings.Repeat("x", maxSaid+10)}, nil, Logs{})
	planned, err := r.Plan(t.Context(), work("plan", ""))
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(planned.GetSaid(), "... the plan said more than this\n"))
	require.Len(t, planned.GetSaid(), maxSaid+len("\n... the plan said more than this\n"))
}

// A plan that fails, such as one whose commit the repository does not hold, says
// why and plans nothing.
func TestAPlanThatFailsSaysWhy(t *testing.T) {
	r := newTestRuns(t, fails{lines: "cloning\n", err: errors.New("deploy: the repository holds no commit 0000000")}, nil, Logs{})
	planned, err := r.Plan(t.Context(), work("plan", ""))
	require.NoError(t, err)
	require.Equal(t, "deploy: the repository holds no commit 0000000", planned.GetError())
	require.Empty(t, planned.GetEnvironments())
	require.Equal(t, "cloning\n", planned.GetSaid())
}

// EACH ENVIRONMENT KEEPS WHAT IT BUILT of one commit, under its own name: neither
// build is the other's.
func TestEachEnvironmentKeepsItsOwnBuildOfACommit(t *testing.T) {
	store := &keeper{}
	for _, environment := range []string{"prod", "staging"} {
		r := newTestRuns(t, keeps{resource: "QmResource", content: strings.NewReader("built for " + environment)}, store, Logs{})
		w := work("build-"+environment, environment)
		running(t, r, w)
		built, err := r.Build(t.Context(), w)
		require.NoError(t, err)
		require.Empty(t, built.GetError())
		require.Len(t, built.GetStored(), 1)
		cid := built.GetStored()[0].GetCid()
		require.Equal(t, registry.Identity{Project: w.ProjectID, Environment: environment, Resource: "QmResource", Commit: w.CommitSHA}, store.ids[cid])
		require.Equal(t, "built for "+environment, string(store.kept[cid]))
	}
}

// AN IMAGE IS KEPT AS A TREE, under the same name an artifact is, held to the same
// limits.
func TestABuildKeepsAnImageAsATree(t *testing.T) {
	store := &keeper{}
	versions := int64(2)
	limits := registry.Limits{Versions: &versions, Destinations: 1}
	r := newTestRuns(t, keeps{resource: "QmResource", content: strings.NewReader("the image's archive"), limits: limits, tree: true}, store, Logs{})
	w := work("build", "prod")
	running(t, r, w)
	built, err := r.Build(t.Context(), w)
	require.NoError(t, err)
	require.Empty(t, built.GetError())
	require.Len(t, built.GetStored(), 1)
	cid := built.GetStored()[0].GetCid()
	require.Equal(t, []string{cid}, store.trees)
	require.Equal(t, []registry.Limits{limits}, store.limits)
	require.Equal(t, registry.Identity{Project: w.ProjectID, Environment: "prod", Resource: "QmResource", Commit: w.CommitSHA}, store.ids[cid])
	require.Equal(t, "the image's archive", string(store.kept[cid]))
}

func TestABuildKeepsWhatItBuiltAndItsLog(t *testing.T) {
	store := &keeper{}
	size := int64(1 << 20)
	limits := registry.Limits{Size: &size, Destinations: 2}
	r := newTestRuns(t, keeps{resource: "QmResource", content: strings.NewReader("the artifact"), limits: limits}, store, Logs{})
	w := work("build", "prod")
	w.Prelude = "main feeds prod\n"
	running(t, r, w)
	built, err := r.Build(t.Context(), w)
	require.NoError(t, err)
	require.Empty(t, built.GetError())
	require.Len(t, built.GetStored(), 1)
	require.Equal(t, "QmResource", built.GetStored()[0].GetResourceId())
	require.Equal(t, uint64(len("the artifact")), built.GetStored()[0].GetBytes())
	require.Equal(t, registry.Identity{Project: w.ProjectID, Environment: "prod", Resource: "QmResource", Commit: w.CommitSHA},
		store.ids[built.GetStored()[0].GetCid()], "an artifact is kept as its project's, the environment it was built for, its resource's and its commit's")
	require.Equal(t, []registry.Limits{limits}, store.limits, "an artifact is kept held to the limits its build declares")

	sealed, err := r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)
	require.NotEmpty(t, sealed.GetLog())
	require.NotZero(t, sealed.GetBytes())
	lines, statuses := store.log(t, sealed.GetLog())
	p, err := r.manifests.Resolve(t.Context(), w.ProjectID, w.Environment)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"QmResource": w.CommitSHA}, p.Builds, "and the run pinned its commit for what it built")
	require.Equal(t, []string{"main feeds prod", fmt.Sprintf("prod published as revision 2 (%s), running %s for 1 resources", p.Object, w.CommitSHA)}, lines,
		"what the plan said opens the build's log, and what it published ends the run")
	require.Equal(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusClaimed, plmv1.JobStatus_JobStatusSuccess}, statuses,
		"the log opens with the claim and ends with how the job was settled")

	again, err := r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)
	require.True(t, proto.Equal(sealed, again), "a seal sent again, its answer lost, is told what the first was")
	_, statuses = store.log(t, again.GetLog())
	require.Equal(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusClaimed, plmv1.JobStatus_JobStatusSuccess}, statuses, "a log is sealed once")
}

func TestASealedLogIsFollowedWholeUntilItIsLetGo(t *testing.T) {
	dir := t.TempDir()
	r := newTestRuns(t, says{lines: "main feeds prod\n", environments: []string{"prod"}}, nil, Logs{Dir: dir, KeepSealed: 50 * time.Millisecond})
	_, err := r.Plan(t.Context(), work("plan", ""))
	require.NoError(t, err)
	s := sealing("plan", plmv1.JobStatus_JobStatusSuccess)
	s.Said = []string{"queued job j for prod"}
	_, err = r.Seal(t.Context(), s)
	require.NoError(t, err)

	late, err := r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "plan", Attempt: 1})
	require.NoError(t, err, "a follower that comes as the run ends reads it")
	lines, statuses := eventsOf(t, late.(*events).read)
	late.Close()
	require.Equal(t, []string{"main feeds prod", "queued job j for prod"}, lines, "plm's own lines close the log")
	require.Equal(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusClaimed, plmv1.JobStatus_JobStatusSuccess}, statuses)

	require.Eventually(t, func() bool {
		_, err := r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "plan", Attempt: 1})
		return connect.CodeOf(err) == connect.CodeNotFound
	}, 5*time.Second, 5*time.Millisecond, "and is let go after KeepSealed")
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestAFailedBuildKeepsWhatItPrintedThenWhy(t *testing.T) {
	store := &keeper{}
	r := newTestRuns(t, fails{lines: "undefined: Frobnicate\n", err: errors.New("compile error")}, store, Logs{})
	built, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	require.Equal(t, "compile error", built.GetError())
	sealed, err := r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusFailed))
	require.NoError(t, err)
	lines, _ := store.log(t, sealed.GetLog())
	require.Equal(t, []string{"undefined: Frobnicate", "error: compile error"}, lines)
}

func TestAPanickingBuildIsAFailedOne(t *testing.T) {
	r := newTestRuns(t, panics{}, nil, Logs{})
	built, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	require.Contains(t, built.GetError(), "builder panicked: nil map write")
	planned, err := r.Plan(t.Context(), work("plan", ""))
	require.NoError(t, err)
	require.Contains(t, planned.GetError(), "builder panicked")
}

func TestABuilderRunsOneRunAtATimeAndACancelStopsIt(t *testing.T) {
	build := newWaits()
	r := newTestRuns(t, build, nil, Logs{})
	done := make(chan *builderv1.Built, 1)
	go func() {
		built, err := r.Build(context.Background(), work("build", "prod"))
		require.NoError(t, err)
		done <- built
	}()
	<-build.started

	_, err := r.Plan(t.Context(), work("plan", ""))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorIs(t, err, builderclient.ErrBusy)
	_, err = r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "a run still going is not sealed")

	require.NoError(t, r.Cancel(t.Context(), &builderv1.Run{JobId: "another", Attempt: 1}), "another run is nothing to stop")
	require.NoError(t, r.Cancel(t.Context(), &builderv1.Run{JobId: "build", Attempt: 1}))
	built := <-done
	require.Equal(t, context.Canceled.Error(), built.GetError())
	require.True(t, built.GetCancelled())
}

func TestTheEndOfTheCallThatAskedEndsTheRun(t *testing.T) {
	build := newWaits()
	r := newTestRuns(t, build, nil, Logs{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan *builderv1.Built, 1)
	go func() {
		built, err := r.Build(ctx, work("build", "prod"))
		require.NoError(t, err)
		done <- built
	}()
	<-build.started
	cancel()
	built := <-done
	require.Equal(t, context.Canceled.Error(), built.GetError())
	require.False(t, built.GetCancelled(), "a caller gone is not a cancel")
}

func TestADiscardedLogIsNotKept(t *testing.T) {
	store := &keeper{}
	r := newTestRuns(t, says{lines: "half a build\n"}, store, Logs{})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	s := sealing("build", plmv1.JobStatus_JobStatusOpen)
	s.Discard = true
	sealed, err := r.Seal(t.Context(), s)
	require.NoError(t, err)
	require.Empty(t, sealed.GetLog())
	require.Empty(t, store.kept)
}

func TestALogPastItsCapIsCutAndTheBuildCarriesOn(t *testing.T) {
	store := &keeper{}
	long := strings.Repeat("well past the cap ", 8) + "\n"
	r := newTestRuns(t, says{lines: "first line\n" + long + "and more\n"}, store, Logs{MaxBytes: 64})
	built, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	require.Empty(t, built.GetError(), "a full log must not look like a broken pipe to the build")
	sealed, err := r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)
	lines, statuses := store.log(t, sealed.GetLog())
	require.Equal(t, "first line", lines[0])
	require.True(t, strings.HasPrefix(lines[1], "... the log was cut at "), lines[1])
	require.Len(t, lines, 2, "past the cap the output goes, and the log says so once")
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, statuses[len(statuses)-1], "but the run's end still goes in")
}

func TestALineLongerThanAMessageIsSentInPieces(t *testing.T) {
	store := &keeper{}
	r := newTestRuns(t, says{lines: strings.Repeat("y", maxMessage+5)}, store, Logs{})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	sealed, err := r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)
	lines, _ := store.log(t, sealed.GetLog())
	require.Equal(t, []string{strings.Repeat("y", maxMessage), "yyyyy"}, lines, "a line the run had not ended is still something it said")
}

// deploys is a configuration push's run: it hands over what it compiled, times times.
type deploys struct {
	compiled manifests.Publication
	times    int
}

func (deploys) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) {
	return nil, nil
}

func (d deploys) Run(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
	for range d.times {
		if err := out.Deploy(d.compiled); err != nil {
			return err
		}
	}
	return nil
}

// A RUN PUBLISHES ITS DEPLOYMENT AS COMPILED, under the run's project and
// environment: a publication cut into no views is not one published whole.
func TestABuildPublishesWhatItCompiled(t *testing.T) {
	for name, tc := range map[string]struct {
		compiled manifests.Publication
		whole    bool
		views    map[string]manifests.ObjectID
	}{
		"whole":    {compiled: manifests.Publication{Compiled: []byte("the object"), Hosts: []string{"shop.example.com"}}, whole: true},
		"cut":      {compiled: manifests.Publication{Compiled: []byte("the object"), Views: []manifests.View{{Destination: "region-1", Compiled: []byte("a view"), Hosts: []string{"a.example.com"}}}}, views: map[string]manifests.ObjectID{"region-1": manifests.IDOf([]byte("a view"))}},
		"cut none": {compiled: manifests.Publication{Compiled: []byte("the object"), Views: []manifests.View{}}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRuns(t, deploys{compiled: tc.compiled, times: 1}, &keeper{}, Logs{})
			w := work("build", "prod")
			built, err := r.Build(t.Context(), w)
			require.NoError(t, err)
			require.Empty(t, built.GetError())
			p, err := r.manifests.Resolve(t.Context(), w.ProjectID, w.Environment)
			require.NoError(t, err)
			require.Equal(t, uint64(1), p.Revision)
			require.Equal(t, manifests.IDOf(tc.compiled.Compiled), p.Object)
			m, _, err := r.manifests.Manifest(t.Context(), w.ProjectID, w.Environment)
			require.NoError(t, err)
			require.Equal(t, tc.whole, m.Whole)
			require.Len(t, m.Views, len(tc.views))
			for destination, id := range tc.views {
				require.Equal(t, id, m.Views[destination])
			}
		})
	}
}

func TestARunDeploysItsEnvironmentOnce(t *testing.T) {
	r := newTestRuns(t, deploys{compiled: manifests.Publication{Compiled: []byte("x")}, times: 2}, &keeper{}, Logs{})
	built, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	require.Contains(t, built.GetError(), "a run compiles its environment once")

	w := work("plan", "")
	out := &output{writer: writer{l: &runLog{work: w}, r: r}, runs: r, work: w}
	require.ErrorContains(t, out.Deploy(manifests.Publication{}), "a plan compiles no deployment")
}

func TestAnArtifactNeedsAnEnvironmentAResourceContentAndAStore(t *testing.T) {
	for name, tc := range map[string]struct {
		environment string
		build       keeps
		store       Assets
	}{
		"a plan":               {"", keeps{resource: "QmR", content: strings.NewReader("x")}, &keeper{}},
		"no resource":          {"prod", keeps{content: strings.NewReader("x")}, &keeper{}},
		"no content":           {"prod", keeps{resource: "QmR"}, &keeper{}},
		"no store":             {"prod", keeps{resource: "QmR", content: strings.NewReader("x")}, nil},
		"a store that refuses": {"prod", keeps{resource: "QmR", content: strings.NewReader("x")}, &keeper{err: errors.New("storage is down")}},
		"a store with no cid":  {"prod", keeps{resource: "QmR", content: strings.NewReader("x")}, &keeper{none: true}},
		"an image it refuses":  {"prod", keeps{resource: "QmR", content: strings.NewReader("x"), tree: true}, &keeper{err: errors.New("not a tar")}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTestRuns(t, tc.build, tc.store, Logs{})
			w := work("build", tc.environment)
			out := &output{writer: writer{l: &runLog{work: w}, r: r}, runs: r, work: w}
			require.Error(t, tc.build.Run(t.Context(), w, out))
			require.Empty(t, out.stored)
		})
	}
}

func TestAStoreThatRefusesTheLogCostsTheLogAndNotTheSeal(t *testing.T) {
	r := newTestRuns(t, says{lines: "built\n"}, &keeper{err: errors.New("storage is down")}, Logs{})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	sealed, err := r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)
	require.Empty(t, sealed.GetLog())
}

// shortStore reads four bytes, stops, and answers with a cid — a store that broke
// the half of its contract an io.Reader cannot state.
type shortStore struct{}

func (shortStore) Put(_ context.Context, _ storage.Address, _ string, _ storage.Object, content io.Reader) (storage.Version, error) {
	raw := make([]byte, 4)
	content.Read(raw)
	return storage.Version{Record: storage.VersionRecord{RootCID: "cid-short"}}, nil
}

func (shortStore) Keep(context.Context, registry.Identity, registry.Limits, io.Reader) (registry.Kept, error) {
	return registry.Kept{}, errors.New("a short store keeps no artifact")
}

func (shortStore) KeepTree(context.Context, registry.Identity, registry.Limits, io.Reader) (registry.Kept, error) {
	return registry.Kept{}, errors.New("a short store keeps no artifact")
}

// swallowingStore reads what it is handed, ignores a read that failed, and answers
// with a cid anyway.
type swallowingStore struct{}

func (swallowingStore) Put(_ context.Context, _ storage.Address, _ string, _ storage.Object, content io.Reader) (storage.Version, error) {
	io.Copy(io.Discard, content)
	return storage.Version{Record: storage.VersionRecord{RootCID: "cid-swallowed"}}, nil
}

func (swallowingStore) Keep(context.Context, registry.Identity, registry.Limits, io.Reader) (registry.Kept, error) {
	return registry.Kept{}, errors.New("a swallowing store keeps no artifact")
}

func (swallowingStore) KeepTree(context.Context, registry.Identity, registry.Limits, io.Reader) (registry.Kept, error) {
	return registry.Kept{}, errors.New("a swallowing store keeps no artifact")
}

func TestAStoreThatStoppedReadingDoesNotGetToNameTheLog(t *testing.T) {
	r := newTestRuns(t, says{lines: "cloning\ncompiling\nlinking\n"}, shortStore{}, Logs{})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	_, err = r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.ErrorContains(t, err, "stopped before its end")
}

// truncates is a build that shortens its own log file under it, which is what the
// log's own size measurement is against.
type truncates struct{ dir string }

func (truncates) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) {
	return nil, nil
}

func (t truncates) Run(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
	io.WriteString(out, "cloning\n")
	files, err := filepath.Glob(filepath.Join(t.dir, "*.log"))
	if err != nil || len(files) != 1 {
		return errors.New("no log file")
	}
	return os.Truncate(files[0], 0)
}

func TestALogThatLostBytesIsNotStoredShort(t *testing.T) {
	for name, store := range map[string]Assets{"a store": &keeper{}, "a store that swallows the error": swallowingStore{}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			r := newTestRuns(t, truncates{dir: dir}, store, Logs{Dir: dir})
			built, err := r.Build(t.Context(), work("build", "prod"))
			require.NoError(t, err)
			require.Empty(t, built.GetError())
			_, err = r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
			require.Error(t, err, "a log this builder cannot read back whole is named by nothing")
		})
	}
}

func TestALogThatCannotBeReadBackIsAnError(t *testing.T) {
	r := newTestRuns(t, says{lines: "one line\n"}, &keeper{}, Logs{})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	r.mu.Lock()
	l := r.logs[runKey("build", 1)]
	r.mu.Unlock()
	require.NoError(t, l.log.Unlink())
	_, err = r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
}

func TestALogWhoseNameWentIsKeptAnyway(t *testing.T) {
	store := &keeper{}
	dir := t.TempDir()
	r := newTestRuns(t, says{lines: "one line\n"}, store, Logs{Dir: dir})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.NoError(t, os.Remove(files[0]), "somebody else's removal of the name, which is what a tmp sweep is")
	sealed, err := r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)
	lines, _ := store.log(t, sealed.GetLog())
	require.Equal(t, []string{"one line"}, lines)
}

func TestARunWithNowhereToWriteItsLogIsTurnedDown(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	r := newTestRuns(t, says{}, nil, Logs{Dir: blocked})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorContains(t, err, "log directory")
}

func TestALogIsNeverOpenedThroughASymlinkPlantedAtItsPath(t *testing.T) {
	dir := t.TempDir()
	r := newTestRuns(t, says{}, nil, Logs{Dir: dir})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	planted := strings.Replace(files[0], ".1.log", ".2.log", 1)

	victim := filepath.Join(t.TempDir(), "authorized_keys")
	const secret = "ssh-ed25519 AAAA-the-operators-own-key\n"
	require.NoError(t, os.WriteFile(victim, []byte(secret), 0o600))
	require.NoError(t, os.Symlink(victim, planted))

	again := work("build", "prod")
	again.Attempt = 2
	_, err = r.Build(t.Context(), again)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a builder that cannot open a log of its own does not run the build")
	kept, err := os.ReadFile(victim)
	require.NoError(t, err)
	require.Equal(t, secret, string(kept), "the file the link pointed at was not written through")
}

func TestTheLogDirectoryIsOneNobodyElseCanWriteIn(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "tau-builder-logs")
	require.NoError(t, os.Mkdir(shared, 0o777))
	// Shared whatever the umask took off it.
	require.NoError(t, os.Chmod(shared, 0o777))
	r := newTestRuns(t, says{}, nil, Logs{Dir: shared})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	fi, err := os.Lstat(shared)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "a shared directory is tightened before a run writes in it")

	logs, err := Logs{}.withDefaults()
	require.NoError(t, err)
	require.Equal(t, defaultLogDir(), logs.Dir)
	require.Equal(t, int64(DefaultMaxLogBytes), logs.MaxBytes)
	require.Equal(t, DefaultSealWithin, logs.SealWithin)
	require.Equal(t, DefaultKeepWithin, logs.KeepWithin)
	require.Equal(t, DefaultKeepSealed, logs.KeepSealed)
	_, err = Logs{KeepSealed: -1}.withDefaults()
	require.Error(t, err)
}

func TestARunningBuildsLogIsFollowedWhileItIsBeingWritten(t *testing.T) {
	build := &speaks{lines: make(chan string), started: make(chan struct{})}
	r := newTestRuns(t, build, &keeper{}, Logs{})
	done := make(chan error, 1)
	go func() {
		_, err := r.Build(context.Background(), work("build", "prod"))
		done <- err
	}()
	<-build.started

	following, err := r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 1})
	require.NoError(t, err)
	defer following.Close()
	first, err := following.Receive()
	require.NoError(t, err)
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, first.GetStatus())
	build.lines <- "cloning\n"
	next, err := following.Receive()
	require.NoError(t, err)
	require.Equal(t, "cloning", next.GetMessage())

	snapshot, err := r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 1, Snapshot: true})
	require.NoError(t, err)
	lines, statuses := eventsOf(t, snapshot.(*events).read)
	require.Equal(t, []string{"cloning"}, lines, "a snapshot is what the log holds now")
	require.Equal(t, []plmv1.JobStatus{plmv1.JobStatus_JobStatusClaimed}, statuses)
	snapshot.Close()

	resumed, err := r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 1, Offset: next.GetOffset(), Snapshot: true})
	require.NoError(t, err)
	_, err = resumed.Receive()
	require.ErrorIs(t, err, io.EOF, "a follower resuming at the end has nothing more yet")
	resumed.Close()

	close(build.lines)
	require.NoError(t, <-done)
	_, err = r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.NoError(t, err)
	last, err := following.Receive()
	require.NoError(t, err)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, last.GetStatus(), "the seal is the follower's last event")
	_, err = following.Receive()
	require.ErrorIs(t, err, io.EOF)
}

// speaks is a build that writes each line it is handed until they stop.
type speaks struct {
	lines   chan string
	started chan struct{}
}

func (*speaks) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) {
	return nil, nil
}

func (s *speaks) Run(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
	close(s.started)
	for line := range s.lines {
		io.WriteString(out, line)
	}
	return nil
}

func TestFollowRefusesWhatItCannotAnswer(t *testing.T) {
	r := newTestRuns(t, says{}, nil, Logs{})
	_, err := r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 0})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 1})
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	_, err = r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	_, err = r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 1, Offset: 1 << 20})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "an offset past the end is the caller's arithmetic")

	r.mu.Lock()
	l := r.logs[runKey("build", 1)]
	r.mu.Unlock()
	require.NoError(t, l.log.Unlink())
	_, err = r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 1})
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a log it cannot open is said so")
}

func TestALogNobodySealsIsLetGo(t *testing.T) {
	dir := t.TempDir()
	r := newTestRuns(t, says{lines: "built\n"}, nil, Logs{Dir: dir, SealWithin: 10 * time.Millisecond})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := r.Follow(t.Context(), &plmv1.FollowRequest{JobId: "build", Attempt: 1})
		return connect.CodeOf(err) == connect.CodeNotFound
	}, 5*time.Second, 10*time.Millisecond)
	_, err = r.Seal(t.Context(), sealing("build", plmv1.JobStatus_JobStatusSuccess))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a log let go is not sealed")
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestARetryOfARunReplacesTheLogItLeft(t *testing.T) {
	dir := t.TempDir()
	r := newTestRuns(t, says{lines: "built\n"}, nil, Logs{Dir: dir})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	_, err = r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, files, 1, "the same run again is one log")

	again := work("build", "prod")
	again.Attempt = 2
	_, err = r.Build(t.Context(), again)
	require.NoError(t, err)
	files, err = filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, files, 2, "two attempts of one job write different files")
}

func TestClosingRunsDropsEveryLogAndStopsTheRunInHand(t *testing.T) {
	dir := t.TempDir()
	build := newWaits()
	r, err := NewRuns(build, nil, nil, now{}, Logs{Dir: dir})
	require.NoError(t, err)
	done := make(chan *builderv1.Built, 1)
	go func() {
		built, err := r.Build(context.Background(), work("build", "prod"))
		require.NoError(t, err)
		done <- built
	}()
	<-build.started
	require.NoError(t, r.Close())
	require.Equal(t, context.Canceled.Error(), (<-done).GetError())
	files, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestAWriteToAnEndedLogIsReportedToTheBuild(t *testing.T) {
	r := newTestRuns(t, says{}, nil, Logs{})
	_, err := r.Build(t.Context(), work("build", "prod"))
	require.NoError(t, err)
	r.mu.Lock()
	l := r.logs[runKey("build", 1)]
	r.mu.Unlock()
	r.end(l)
	r.end(l)
	n, err := writer{l: l, r: r}.Write([]byte("late"))
	require.ErrorIs(t, err, livelog.ErrClosed)
	require.Zero(t, n)
	require.ErrorIs(t, r.status(l, plmv1.JobStatus_JobStatusSuccess), livelog.ErrClosed)
}
