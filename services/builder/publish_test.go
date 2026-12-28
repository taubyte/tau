package builder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	registry "github.com/taubyte/tau/services/registry/client"
)

// push is what the next run makes: a configuration push hands over compiled, a code
// push keeps an artifact for resource, and either may fail after.
type push struct {
	compiled *manifests.Publication
	resource string
	fails    error
}

// pushed runs whatever push the test last set.
type pushed struct{ next *push }

func (pushed) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) {
	return nil, nil
}

func (p pushed) Run(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
	if p.next.compiled != nil {
		if err := out.Deploy(*p.next.compiled); err != nil {
			return err
		}
	}
	if p.next.resource != "" {
		if err := out.Asset(ctx, p.next.resource, registry.Limits{}, strings.NewReader("built at "+w.CommitSHA)); err != nil {
			return err
		}
	}
	return p.next.fails
}

// refusing is manifests' table refusing what a test lines up, call by call: each
// method's next error, nil passing the call through to the table under it.
type refusing struct {
	manifests.Table
	resolve, manifest, object, publish []error
}

func next(errs *[]error) error {
	if len(*errs) == 0 {
		return nil
	}
	err := (*errs)[0]
	*errs = (*errs)[1:]
	return err
}

func (f *refusing) Resolve(ctx context.Context, project, environment string) (manifests.Pointer, error) {
	if err := next(&f.resolve); err != nil {
		return manifests.Pointer{}, err
	}
	return f.Table.Resolve(ctx, project, environment)
}

func (f *refusing) Manifest(ctx context.Context, project, environment string) (manifests.Manifest, manifests.ObjectID, error) {
	if err := next(&f.manifest); err != nil {
		return manifests.Manifest{}, "", err
	}
	return f.Table.Manifest(ctx, project, environment)
}

func (f *refusing) Object(ctx context.Context, id manifests.ObjectID) ([]byte, error) {
	if err := next(&f.object); err != nil {
		return nil, err
	}
	return f.Table.Object(ctx, id)
}

func (f *refusing) Publish(ctx context.Context, p manifests.Publication) (manifests.ObjectID, error) {
	if err := next(&f.publish); err != nil {
		return "", err
	}
	return f.Table.Publish(ctx, p)
}

// runsOver is runs of exec keeping their artifacts and logs in store, publishing to
// table.
func runsOver(t *testing.T, exec builderclient.Executor, store *keeper, table manifests.Table) *Runs {
	t.Helper()
	r, err := NewRuns(exec, store, table, now{}, Logs{Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })
	return r
}

// built is w built by r, and the lines of its log once sealed.
func built(t *testing.T, r *Runs, store *keeper, w builderclient.Work) (*builderv1.Built, []string) {
	t.Helper()
	b, err := r.Build(t.Context(), w)
	require.NoError(t, err)
	sealed, err := r.Seal(t.Context(), &builderv1.Sealing{Run: &builderv1.Run{JobId: w.JobID, Attempt: w.Attempt}, Status: plmv1.JobStatus_JobStatusSuccess})
	require.NoError(t, err)
	lines, _ := store.log(t, sealed.GetLog())
	return b, lines
}

// pointer is what w's environment runs.
func pointer(t *testing.T, r *Runs, w builderclient.Work) manifests.Pointer {
	t.Helper()
	p, err := r.manifests.Resolve(t.Context(), w.ProjectID, w.Environment)
	require.NoError(t, err)
	return p
}

// unpublished is w's environment running nothing.
func unpublished(t *testing.T, r *Runs, w builderclient.Work) {
	t.Helper()
	_, err := r.manifests.Resolve(t.Context(), w.ProjectID, w.Environment)
	require.ErrorIs(t, err, manifests.ErrNotPublished)
}

func cut() *manifests.Publication {
	return &manifests.Publication{
		Compiled: []byte("prod as compiled"), Hosts: []string{"shop.example.com"},
		Views: []manifests.View{{Destination: "region-1", Compiled: []byte("region-1's view"), Hosts: []string{"shop.example.com"}}},
	}
}

// A CONFIGURATION PUSH IS PUBLISHED ONE REVISION PAST WHAT ITS ENVIRONMENT RUNS; one
// that compiled to what already runs moves nothing, and the log says which.
func TestARunPublishesOneRevisionPastWhatItsEnvironmentRuns(t *testing.T) {
	store := &keeper{}
	p := &push{compiled: cut()}
	r := newTestRuns(t, pushed{p}, store, Logs{})

	w := work("first", "prod")
	b, lines := built(t, r, store, w)
	require.Empty(t, b.GetError())
	got := pointer(t, r, w)
	require.Equal(t, uint64(1), got.Revision)
	require.Equal(t, manifests.IDOf(p.compiled.Compiled), got.Object)
	require.Equal(t, []string{"shop.example.com"}, got.Hosts)
	require.Contains(t, lines, fmt.Sprintf("prod published as revision 1 (%s)", got.Object))

	_, lines = built(t, r, store, work("again", "prod"))
	require.Contains(t, lines, fmt.Sprintf("prod unchanged at revision 1 (%s)", got.Object))

	// A NEW SET OF DESTINATIONS IS A NEW REVISION, though the whole object is the same.
	p.compiled.Views = append(p.compiled.Views, manifests.View{Destination: "region-2", Compiled: []byte("region-2's view")})
	built(t, r, store, work("views", "prod"))
	require.Equal(t, uint64(2), pointer(t, r, w).Revision)

	p.compiled.Compiled = []byte("prod as compiled again, changed")
	built(t, r, store, work("changed", "prod"))
	got = pointer(t, r, w)
	require.Equal(t, uint64(3), got.Revision)
	require.Equal(t, manifests.IDOf(p.compiled.Compiled), got.Object)
}

// A CODE PUSH PUBLISHES WHAT ITS ENVIRONMENT RUNS AGAIN, its objects, views and names
// unchanged, pinning the commit it built; a configuration push after carries every
// pin forward.
func TestACodePushPinsItsCommitInWhatItsEnvironmentRuns(t *testing.T) {
	store := &keeper{}
	p := &push{compiled: cut()}
	r := newTestRuns(t, pushed{p}, store, Logs{})
	built(t, r, store, work("configures", "prod"))
	first := pointer(t, r, work("configures", "prod"))

	const code = "89abcdef0123456789abcdef0123456789abcdef"
	w := work("code", "prod")
	w.CommitSHA = code
	p.compiled, p.resource = nil, "QmHome"
	b, lines := built(t, r, store, w)
	require.Empty(t, b.GetError())
	got := pointer(t, r, w)
	require.Equal(t, uint64(2), got.Revision)
	require.Equal(t, first.Object, got.Object, "the same object")
	require.Equal(t, first.Hosts, got.Hosts)
	require.Equal(t, map[string]string{"QmHome": code}, got.Builds)
	m, _, err := r.manifests.Manifest(t.Context(), w.ProjectID, w.Environment)
	require.NoError(t, err)
	require.Equal(t, manifests.IDOf([]byte("region-1's view")), m.Views["region-1"], "and the same views")
	require.Equal(t, []string{"shop.example.com"}, m.Hosts["region-1"])
	require.Contains(t, lines, fmt.Sprintf("prod published as revision 2 (%s), running %s for 1 resources", got.Object, code))

	p.compiled, p.resource = cut(), ""
	_, lines = built(t, r, store, work("configures again", "prod"))
	require.Contains(t, lines, fmt.Sprintf("prod unchanged at revision 2 (%s)", got.Object), "the same configuration keeps what runs")

	p.compiled.Compiled = []byte("prod as compiled again, changed")
	built(t, r, store, work("changed", "prod"))
	got = pointer(t, r, w)
	require.Equal(t, uint64(3), got.Revision)
	require.Equal(t, map[string]string{"QmHome": code}, got.Builds, "a configuration push carries the pins forward")
}

// AN ENVIRONMENT PUBLISHED WHOLE stays whole when a code push publishes it again.
func TestACodePushKeepsAWholeEnvironmentWhole(t *testing.T) {
	store := &keeper{}
	r := newTestRuns(t, pushed{&push{resource: "QmHome"}}, store, Logs{})
	w := work("code", "prod")
	running(t, r, w)
	b, _ := built(t, r, store, w)
	require.Empty(t, b.GetError())
	m, _, err := r.manifests.Manifest(t.Context(), w.ProjectID, w.Environment)
	require.NoError(t, err)
	require.True(t, m.Whole)
	require.Equal(t, map[string]string{"QmHome": w.CommitSHA}, pointer(t, r, w).Builds)
}

// A CODE PUSH FOR AN ENVIRONMENT NOTHING RUNS has nothing to pin its build in.
func TestACodePushForAnEnvironmentNothingRunsFails(t *testing.T) {
	store := &keeper{}
	r := newTestRuns(t, pushed{&push{resource: "QmHome"}}, store, Logs{})
	w := work("code", "prod")
	b, _ := built(t, r, store, w)
	require.Contains(t, b.GetError(), "prod runs nothing for what this push built to run in")
	require.Len(t, b.GetStored(), 1, "what it kept is still said")
	unpublished(t, r, w)
}

// WHAT A FAILED RUN COMPILED NEVER RUNS.
func TestAFailedRunPublishesNothing(t *testing.T) {
	store := &keeper{}
	r := newTestRuns(t, pushed{&push{compiled: cut(), fails: errors.New("a bare path did not build")}}, store, Logs{})
	w := work("failed", "prod")
	b, lines := built(t, r, store, w)
	require.Equal(t, "a bare path did not build", b.GetError())
	require.Equal(t, []string{"error: a bare path did not build"}, lines)
	unpublished(t, r, w)
}

// cancels is a run plm cancels once it has compiled, before it can publish.
type cancels struct{ runs *Runs }

func (cancels) Plan(context.Context, builderclient.Work, io.Writer) ([]string, error) {
	return nil, nil
}

func (c *cancels) Run(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
	if err := out.Deploy(*cut()); err != nil {
		return err
	}
	return c.runs.Cancel(ctx, &builderv1.Run{JobId: w.JobID, Attempt: w.Attempt})
}

// A RUN CANCELLED BEFORE IT PUBLISHED publishes nothing, whatever it made.
func TestACancelledRunPublishesNothing(t *testing.T) {
	store := &keeper{}
	c := &cancels{}
	c.runs = newTestRuns(t, c, store, Logs{})
	w := work("cancelled", "prod")
	b, _ := built(t, c.runs, store, w)
	require.Contains(t, b.GetError(), "the run ended before publishing")
	require.True(t, b.GetCancelled())
	unpublished(t, c.runs, w)
}

// ANOTHER PUBLISH MOVING THE ENVIRONMENT ON is read again, a few times, and what is
// still arriving is waited for the same way.
func TestAPublishThatIsOvertakenIsReadAgain(t *testing.T) {
	store := &keeper{}
	table := &refusing{Table: manifeststest.Memory(t), publish: []error{manifests.ErrStaleRevision}}
	r := runsOver(t, pushed{&push{compiled: cut()}}, store, table)
	w := work("overtaken", "prod")
	b, _ := built(t, r, store, w)
	require.Empty(t, b.GetError())
	require.Equal(t, uint64(1), pointer(t, r, w).Revision)

	stale := []error{manifests.ErrStaleRevision, manifests.ErrStaleRevision, manifests.ErrStaleRevision, manifests.ErrStaleRevision, manifests.ErrStaleRevision}
	r = runsOver(t, pushed{&push{compiled: cut()}}, store, &refusing{Table: manifeststest.Memory(t), publish: stale})
	b, _ = built(t, r, store, w)
	require.Contains(t, b.GetError(), manifests.ErrStaleRevision.Error(), "past its tries it gives up")
	unpublished(t, r, w)

	arriving := &refusing{Table: manifeststest.Memory(t)}
	r = runsOver(t, pushed{&push{resource: "QmHome"}}, store, arriving)
	running(t, r, w)
	arriving.manifest = []error{manifests.ErrNotPublished, manifests.ErrNotPublished, manifests.ErrNotPublished, manifests.ErrNotPublished, manifests.ErrNotPublished}
	b, _ = built(t, r, store, w)
	require.Contains(t, b.GetError(), "still arriving")
	require.Empty(t, pointer(t, r, w).Builds, "and pins nothing")
}

// landed is manifests' table taking the first publish and losing its answer.
type landed struct {
	manifests.Table
	lost bool
}

func (l *landed) Publish(ctx context.Context, p manifests.Publication) (manifests.ObjectID, error) {
	id, err := l.Table.Publish(ctx, p)
	if err != nil || l.lost {
		return id, err
	}
	l.lost = true
	return "", connect.NewError(connect.CodeUnavailable, errors.New("stream reset"))
}

// A READ OR A PUBLISH THE NETWORK LOST IS SENT AGAIN, as its answer says to, and a
// publish that landed before its answer was lost is not published twice.
func TestAPublishTheNetworkLostIsSentAgain(t *testing.T) {
	reset := connect.NewError(connect.CodeUnavailable, errors.New("stream reset"))
	store := &keeper{}
	w := work("lost", "prod")
	r := runsOver(t, pushed{&push{compiled: cut()}}, store, &refusing{Table: manifeststest.Memory(t), resolve: []error{reset}, publish: []error{reset}})
	b, _ := built(t, r, store, w)
	require.Empty(t, b.GetError())
	require.Equal(t, uint64(1), pointer(t, r, w).Revision)

	r = runsOver(t, pushed{&push{compiled: cut()}}, store, &landed{Table: manifeststest.Memory(t)})
	b, _ = built(t, r, store, w)
	require.Empty(t, b.GetError())
	require.Equal(t, uint64(1), pointer(t, r, w).Revision, "the publish that landed is the one revision")
}

// A RUN THAT COULD NOT READ OR WRITE WHAT ITS ENVIRONMENT RUNS DID NOT SUCCEED, and
// says which read or write failed.
func TestARunThatCouldNotPublishFails(t *testing.T) {
	down := errors.New("manifests is down")
	for name, tc := range map[string]struct {
		code  bool
		fault refusing
		says  string
	}{
		"resolve":      {fault: refusing{resolve: []error{down}}, says: "builder: reading what prod runs: manifests is down"},
		"manifest":     {code: true, fault: refusing{manifest: []error{down}}, says: "builder: reading what prod lists: manifests is down"},
		"the object":   {code: true, fault: refusing{object: []error{down}}, says: "builder: reading what prod runs: manifests is down"},
		"a view":       {code: true, fault: refusing{object: []error{nil, down}}, says: "builder: reading what prod runs in region-1: manifests is down"},
		"the publish":  {fault: refusing{publish: []error{down}}, says: "builder: publishing prod: manifests is down"},
		"code publish": {code: true, fault: refusing{publish: []error{down}}, says: "builder: publishing prod: manifests is down"},
	} {
		t.Run(name, func(t *testing.T) {
			store := &keeper{}
			p := &push{compiled: cut()}
			table := &refusing{Table: manifeststest.Memory(t)}
			r := runsOver(t, pushed{p}, store, table)
			w := work("refused", "prod")
			if tc.code {
				built(t, r, store, work("configures", "prod"))
				p.compiled, p.resource = nil, "QmHome"
			}
			tc.fault.Table = table.Table
			*table = tc.fault
			b, _ := built(t, r, store, w)
			require.Equal(t, tc.says, b.GetError())
		})
	}
}

func TestARunWithNowhereToPublishFails(t *testing.T) {
	store := &keeper{}
	r, err := NewRuns(pushed{&push{compiled: cut()}}, store, nil, now{}, Logs{Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })
	b, _ := built(t, r, store, work("nowhere", "prod"))
	require.Equal(t, "builder: no manifests to publish to", b.GetError())
}

// A RUN FOR NO PROJECT, or one that made nothing, has nothing to publish.
func TestARunThatMadeNothingToRunPublishesNothing(t *testing.T) {
	store := &keeper{}
	r := newTestRuns(t, pushed{&push{compiled: cut()}}, store, Logs{})
	w := work("no project", "prod")
	w.ProjectID = ""
	b, err := r.Build(t.Context(), w)
	require.NoError(t, err)
	require.Empty(t, b.GetError())
	unpublished(t, r, work("no project", "prod"))

	r = newTestRuns(t, pushed{&push{}}, store, Logs{})
	w = work("nothing", "prod")
	b, lines := built(t, r, store, w)
	require.Empty(t, b.GetError())
	require.Empty(t, lines)
	unpublished(t, r, w)
}
