package jobs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
	"github.com/taubyte/tau/services/builder/buildertest"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

// dispatchHarness is a plm node served on a network, handing every job it claims to
// builders on instances of their own, each serving its runs over the builder's
// protocol and found by discovery. Its claim tick never fires in a test; a job queued
// or a builder done is what moves it, or a test's step.
type dispatchHarness struct {
	*harness
	Jobs plmv1connect.JobServiceClient
}

func newDispatchHarness(t *testing.T) *dispatchHarness {
	t.Helper()
	n := newNetwork(t)
	repos := newRepositories(testRepo)
	n.linking(t, repos)
	n.manifesting(t)
	store, records, clock := newStore(), newRecords(t), newClock()
	s, in, err := n.server(t, Config{ClaimInterval: time.Hour, ReconcileEvery: time.Hour, RecordReadInterval: 10 * time.Millisecond},
		withStore(store), withRecords(records), withClock(clock.now))
	require.NoError(t, err)
	require.NoError(t, s.serve(t.Context()))
	t.Cleanup(func() { s.Close() })

	caller := n.instance(t)
	c, err := rpc.NewClient(caller.Host(), in.ID(), plmclient.Protocol)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return &dispatchHarness{
		harness: &harness{server: s, store: store, records: records, repos: repos, manifests: n.published(t, in), clock: clock, host: in.Host(), net: n, in: in},
		Jobs:    plmv1connect.NewJobServiceClient(c.HTTP(), c.URL()),
	}
}

// finds is whether the plm node's discovery finds a builder at id.
func (h *dispatchHarness) finds(id peer.ID) bool { return slices.Contains(h.builders.Peers(), id) }

// joined is a builder at in, once the plm node finds it: a builder joining is found
// on the claim loop's next tick, which never comes in a test, so it is woken instead.
func (h *dispatchHarness) joined(t *testing.T, in *servicetest.Instance) {
	t.Helper()
	require.Eventually(t, func() bool { return h.finds(in.ID()) }, 10*time.Second, 10*time.Millisecond, "the plm node never found the builder")
	h.busy.wake.ring()
}

// aBuilder is a builder on its own peer, serving runs its test drives: each plan and
// plm waits for the test to say how it goes.
type aBuilder struct {
	node   *servicetest.Instance
	host   host.Host
	listen *rpc.Server
	runs   builderclient.Builder
	assets *fakeAssets

	// handed is each run as it starts, and how it is to go is said on its turn.
	handed chan handed
}

// handed is one run in the builder's hands: what it was given, and where the test
// says how it goes.
type handed struct {
	work builderclient.Work
	ctx  context.Context
	out  io.Writer
	turn chan turn
}

// turn is how a run goes: what it writes, what it keeps, and how it ends.
type turn struct {
	write        string
	keep         string
	environments []string
	err          error
	done         bool
}

// driven is a builder's executor, each run handed to the test.
type driven struct{ r *aBuilder }

func (d driven) Plan(ctx context.Context, w builderclient.Work, out io.Writer) ([]string, error) {
	t := d.wait(ctx, w, out)
	return t.environments, t.err
}

func (d driven) Run(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
	return d.wait(ctx, w, out).err
}

func (d driven) wait(ctx context.Context, w builderclient.Work, out io.Writer) turn {
	h := handed{work: w, ctx: ctx, out: out, turn: make(chan turn)}
	d.r.handed <- h
	for t := range h.turn {
		if t.write != "" {
			io.WriteString(out, t.write)
		}
		if t.keep != "" {
			if o, ok := out.(builderclient.Output); ok {
				o.Asset(ctx, t.keep, registry.Limits{}, stringReader(t.keep))
			}
		}
		if t.done {
			return t
		}
	}
	return turn{err: errors.New("the test let go of the run")}
}

func stringReader(s string) io.Reader { return &onceReader{s: s} }

// onceReader reads s once.
type onceReader struct{ s string }

func (r *onceReader) Read(p []byte) (int, error) {
	if r.s == "" {
		return 0, io.EOF
	}
	n := copy(p, r.s)
	r.s = r.s[n:]
	return n, nil
}

// connect is a builder joining: serving on an instance of its own, found by the plm
// node's discovery.
func (h *dispatchHarness) connect(t *testing.T) *aBuilder {
	t.Helper()
	in := h.net.instance(t)
	h.net.finding(t, in, manifests.Protocol)
	r := &aBuilder{node: in, host: in.Host(), assets: newAssets(), handed: make(chan handed)}
	r.runs = buildertest.Runs(t, in, driven{r}, r.assets, stamped{h.clock}, buildertest.Logs{Dir: t.TempDir()})
	r.listen = buildertest.Serve(t, in, r.runs)
	h.joined(t, in)
	return r
}

// next is the next run the builder is handed by the plm node's claim loop.
func (h *dispatchHarness) next(t *testing.T, r *aBuilder) handed {
	t.Helper()
	select {
	case got := <-r.handed:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("the builder was handed nothing")
		return handed{}
	}
}

// idle returns once no builder holds a run of this node's: what was handed out has
// been settled.
func (h *dispatchHarness) idle(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		h.busy.mu.Lock()
		defer h.busy.mu.Unlock()
		return len(h.busy.held) == 0
	}, 10*time.Second, time.Millisecond)
}

// leave is the builder gone, as a builder whose process ends is: its host, and every
// connection of it, closed, until the plm node no longer finds it.
func (h *dispatchHarness) leave(t *testing.T, r *aBuilder) {
	t.Helper()
	r.listen.Close()
	r.node.Close()
	h.net.gone(r.node)
	require.Eventually(t, func() bool { return !h.finds(r.node.ID()) }, 10*time.Second, 10*time.Millisecond, "the plm node still finds a builder that left")
}

func (r handed) say(t turn) { r.turn <- t }

// following is a follow of a job's first run, attached: it has read the run's first
// event, so whatever the builder says after reaches it.
type following struct {
	stream *connect.ServerStreamForClient[plmv1.Job_Event]
}

func (h *dispatchHarness) follow(t *testing.T, id string) *following {
	t.Helper()
	stream, err := h.Jobs.Follow(t.Context(), connect.NewRequest(&plmv1.FollowRequest{JobId: id, Attempt: 1}))
	require.NoError(t, err)
	require.True(t, stream.Receive(), "the run's first event: %v", stream.Err())
	return &following{stream: stream}
}

// end is the status the run ended in and the lines it wrote, read to the stream's end.
func (f *following) end(t *testing.T) (plmv1.JobStatus, []string) {
	t.Helper()
	var (
		last  plmv1.JobStatus
		lines []string
	)
	for f.stream.Receive() {
		switch k := f.stream.Msg().GetKind().(type) {
		case *plmv1.Job_Event_Status:
			last = k.Status
		case *plmv1.Job_Event_Message:
			lines = append(lines, k.Message)
		}
	}
	require.NoError(t, f.stream.Err())
	return last, lines
}

func TestAJobIsHandedToABuilderAndWhatItProducedComesBack(t *testing.T) {
	h := newDispatchHarness(t)
	h.runs(t, testProject, testEnvironment)
	r := h.connect(t)
	// The builder keeps what it built in its registry, which is what a worker reads.
	h.assets = r.assets

	plan := h.push(t, testRef, testCommit)
	planning := h.next(t, r)
	require.Equal(t, plan, planning.work.JobID)
	require.Equal(t, testRepo, planning.work.RepositoryKey)
	require.Equal(t, testCommit, planning.work.CommitSHA)
	require.Empty(t, planning.work.Environment, "a push is a plan first")
	planning.say(turn{write: "main feeds prod\n", environments: []string{testEnvironment}, done: true})

	building := h.next(t, r)
	require.Equal(t, testEnvironment, building.work.Environment, "the environment job the plan queued is handed to the builder freed by it")
	require.Equal(t, uint32(1), building.work.Attempt)
	require.Equal(t, "main feeds prod\n", building.work.Prelude, "what the plan said opens the build's log")
	require.Equal(t, r.host.ID().String(), h.mustRecord(t, building.work.JobID).Builder, "the record names the builder the run went to")
	followed := h.follow(t, building.work.JobID)
	building.say(turn{write: "compiling\n", keep: "QmResource"})
	building.say(turn{done: true})

	status, lines := followed.end(t)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, status, "the follow, proxied to the builder, ends with how the job was settled")
	require.Contains(t, lines, "compiling")
	require.Contains(t, lines, "main feeds prod")
	h.idle(t)
	rec := h.mustRecord(t, building.work.JobID)
	require.Equal(t, assetCID([]byte("QmResource")), rec.Assets[assetKey(testEnvironment, "QmResource")],
		"an artifact a builder kept is the job's")
	require.NotEmpty(t, rec.Logs, "the log the builder kept is filed on the job")
	cid, err := h.built(testProject, testEnvironment, "QmResource")
	require.NoError(t, err)
	require.Equal(t, assetCID([]byte("QmResource")), cid)
}

func TestABuildersFailureIsTheJobs(t *testing.T) {
	h := newDispatchHarness(t)
	r := h.connect(t)
	h.push(t, testRef, testCommit)
	h.next(t, r).say(turn{environments: []string{testEnvironment}, done: true})

	building := h.next(t, r)
	followed := h.follow(t, building.work.JobID)
	building.say(turn{err: errors.New("the linker gave up"), done: true})
	status, lines := followed.end(t)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, status)
	require.Contains(t, lines, "error: the linker gave up", "the builder's words are the log's last line")
}

func TestABuilderThatGoesAwayLeavesItsJobToTheNext(t *testing.T) {
	h := newDispatchHarness(t)
	first := h.connect(t)
	h.push(t, testRef, testCommit)
	h.next(t, first).say(turn{environments: []string{testEnvironment}, done: true})

	building := h.next(t, first)
	h.leave(t, first)
	h.idle(t)
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, building.work.JobID),
		"a builder gone is not a failed build: the job waits out its claim")
	close(building.turn)

	// THE CLAIM LAPSES, and the queue hands the job to whoever is free.
	h.clock.advance(2 * h.cfg.Queue.VisibilityTimeout)
	second := h.connect(t)
	again := h.next(t, second)
	require.Equal(t, building.work.JobID, again.work.JobID)
	require.Equal(t, uint32(2), again.work.Attempt, "the next run of the same job")
	again.say(turn{done: true})
	h.idle(t)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, building.work.JobID))
}

func TestACancelIsSaidToTheBuilder(t *testing.T) {
	h := newDispatchHarness(t)
	r := h.connect(t)
	h.push(t, testRef, testCommit)
	h.next(t, r).say(turn{environments: []string{testEnvironment}, done: true})

	building := h.next(t, r)
	followed := h.follow(t, building.work.JobID)
	_, err := h.Jobs.Cancel(t.Context(), connect.NewRequest(&plmv1.JobRef{Id: building.work.JobID}))
	require.NoError(t, err)
	<-building.ctx.Done()
	building.say(turn{write: "stopping\n", err: building.ctx.Err(), done: true})

	status, lines := followed.end(t)
	require.Equal(t, plmv1.JobStatus_JobStatusCancelled, status, "the builder stopped the run, and the log ends as the job was left")
	require.Contains(t, lines, "stopping")
}

func TestABuilderRunningSomethingTurnsAnotherRunDown(t *testing.T) {
	h := newDispatchHarness(t)
	r := h.connect(t)
	h.push(t, testRef, testCommit)
	planning := h.next(t, r)

	builders := builderclient.New(h.in)
	t.Cleanup(func() { builders.Close() })
	c, err := builders.At(r.host.ID())
	require.NoError(t, err)
	_, err = c.Build(t.Context(), builderclient.Work{JobID: "another", Attempt: 1, Environment: testEnvironment})
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "one run at a time")
	require.ErrorContains(t, err, builderclient.ErrBusy.Error())

	planning.say(turn{environments: []string{testEnvironment}, done: true})
}

func TestABuilderThatCannotBeReachedCostsTheRunNotTheJob(t *testing.T) {
	h := newDispatchHarness(t)
	// Found serving the builder's protocol, and answering nothing on it: every call to
	// it ends before an answer.
	lost := h.net.instance(t)
	srv, err := rpc.Listen(t.Context(), lost.Host(), builderclient.Protocol, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
	h.joined(t, lost)
	plan := h.push(t, testRef, testCommit)
	require.Eventually(t, func() bool { return h.mustRecord(t, plan).Builder != "" }, 10*time.Second, time.Millisecond, "the job was handed out")
	h.idle(t)
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, plan), "abandoned: the claim lapses and the queue hands it on")
}

func TestABuilderIsOneThatIsFree(t *testing.T) {
	var b busy
	id := peer.ID("a builder")
	require.True(t, b.take(id))
	require.False(t, b.take(id), "a builder holding a run is not free")
	b.release(id)
	rung := b.wake.wait()
	require.True(t, b.take(id))
	b.give(id)
	<-rung
}
