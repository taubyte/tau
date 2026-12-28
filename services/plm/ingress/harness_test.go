package ingress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
	authmock "github.com/taubyte/tau/services/auth/mock"
	settings "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	plmclient "github.com/taubyte/tau/services/plm/client"
	storageclient "github.com/taubyte/tau/services/storage/client"
	"github.com/taubyte/tau/services/storage/storagetest"
)

// The fixture is plm's routes on an instance reaching auth over the network as plm
// does, with plm's own jobs faked, and storage started on the network by the tests
// that reach it.

const (
	testRepoKey  = "github.com/acme/pay"
	testProject  = "01a1e69d-9222-7cb7-aec1-eadfffd7ac13"
	otherProject = "01a1e69d-9222-7cb7-aec1-eadfffd7ac14"
	testJobID    = "9913daff5bd6d6b306ccef31848fe940e88a62ca8b8187435af49c5d6ee39277"
	testToken    = "tau_token"
	testUser     = "user-1"
	testSHA      = "1111111111111111111111111111111111111111"
)

type enqueued struct {
	project       string
	repositoryKey string
	ref           string
	commitSHA     string
}

type fakeJobs struct {
	mu   sync.Mutex
	sent []enqueued
	ctx  context.Context

	enqueue func(push *plmv1.PushEvent) ([]*plmv1.QueuedJob, error)
	get     func(id string) (*plmv1.Job, error)
	list    func(projectID string, emit func(string) error) error
	cancel  func(id string) error
	retry   func(id string) error
	follow  func(id string, run int32, from int64, emit func(*plmv1.Job_Event) error) (int64, error)
	// snapshot answers Snapshot, so a test can tell the two reads apart.
	snapshot func(id string, run int32, from int64, emit func(*plmv1.Job_Event) error) (int64, error)
}

func (f *fakeJobs) Follow(ctx context.Context, id string, run int32, from int64, emit func(*plmv1.Job_Event) error) (int64, error) {
	f.mu.Lock()
	f.ctx = ctx
	f.mu.Unlock()
	if f.follow != nil {
		return f.follow(id, run, from, emit)
	}
	return from, connect.NewError(connect.CodeUnavailable, errors.New("no build of that job is running"))
}

func (f *fakeJobs) Snapshot(ctx context.Context, id string, run int32, from int64, emit func(*plmv1.Job_Event) error) (int64, error) {
	f.mu.Lock()
	f.ctx = ctx
	f.mu.Unlock()
	if f.snapshot != nil {
		return f.snapshot(id, run, from, emit)
	}
	return from, connect.NewError(connect.CodeUnavailable, errors.New("no build of that job is running"))
}

func (f *fakeJobs) Enqueue(ctx context.Context, push *plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
	f.mu.Lock()
	f.sent = append(f.sent, enqueued{push.GetProjectId(), push.GetRepositoryKey(), push.GetRef(), push.GetCommitSha()})
	f.ctx = ctx
	f.mu.Unlock()
	if f.enqueue != nil {
		return f.enqueue(push)
	}
	return []*plmv1.QueuedJob{{Id: testJobID, ProjectId: push.GetProjectId()}}, nil
}

func (f *fakeJobs) Get(ctx context.Context, id string) (*plmv1.Job, error) {
	f.mu.Lock()
	f.ctx = ctx
	f.mu.Unlock()
	if f.get != nil {
		return f.get(id)
	}
	if id != testJobID {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no job %s", id))
	}
	return &plmv1.Job{
		Id:            id,
		Status:        plmv1.JobStatus_JobStatusSuccess,
		RepositoryKey: testRepoKey,
		Ref:           "refs/heads/main",
		CommitSha:     testSHA,
		Timestamp:     1700000000,
		Attempt:       1,
		Logs:          map[string]string{"2026-01-01T00:00:00Z": "bafylog"},
		AssetCid:      map[string]string{"resource-1": "bafyasset"},
		ProjectId:     testProject,
	}, nil
}

func (f *fakeJobs) List(_ context.Context, projectID string, emit func(string) error) error {
	if f.list != nil {
		return f.list(projectID, emit)
	}
	return emit(testJobID)
}

func (f *fakeJobs) Cancel(_ context.Context, id string) error {
	if f.cancel != nil {
		return f.cancel(id)
	}
	return nil
}

func (f *fakeJobs) Retry(_ context.Context, id string) error {
	if f.retry != nil {
		return f.retry(id)
	}
	return nil
}

func (f *fakeJobs) lastContext() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctx
}

func (f *fakeJobs) enqueues() []enqueued {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]enqueued(nil), f.sent...)
}

type harness struct {
	*Service
	links *authmock.Links
	ids   *authmock.Identities
	jobs  *fakeJobs
	clock *clock
	logs  *logs

	mn    *peer.Mocknet
	in    *servicetest.Instance
	nodes []*servicetest.Instance
	// since is the network's faults when the harness was made.
	since uint64
}

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) write(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logs) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func (l *logs) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// newHarness is plm's routes, auth linking testRepoKey to testProject, proven and
// owned by testUser, whose token is testToken.
func newHarness(t *testing.T, cfg Config, opts ...Option) *harness {
	t.Helper()
	links := authmock.NewLinks()
	links.Link(testProject, testRepoKey)
	links.Grant(testProject, testUser, authclient.Owner)
	return newHarnessOver(t, cfg, links, opts...)
}

// newHarnessOver is plm's routes on an instance whose auth keeps links, and verifies
// testToken as testUser and "tok-<name>" as <name>.
func newHarnessOver(t *testing.T, cfg Config, links *authmock.Links, opts ...Option) *harness {
	t.Helper()
	ids := authmock.NewIdentities()
	ids.Issue(testToken, testUser)
	for _, name := range []string{testUser, "mallory", "x"} {
		ids.Issue("tok-"+name, name)
	}
	mn := peertest.Net(t)
	auth := servicetest.New(t, mn)
	auth.Start(t, service.Auth, links.On(auth.For(t, service.Auth)).Verifying(ids))
	in := servicetest.New(t, mn, auth)
	h := &harness{
		links: links,
		ids:   ids,
		jobs:  &fakeJobs{},
		clock: &clock{at: time.Unix(1700000000, 0).UTC()},
		logs:  &logs{},
		mn:    mn,
		in:    in,
		nodes: []*servicetest.Instance{auth, in},
	}
	h.found(t, authclient.Protocol)
	svc, err := New(servicetest.As(in, plmclient.Descriptor.Name), cfg, h.jobs,
		append([]Option{WithClock(h.clock.now), WithLogger(h.logs.write)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { svc.Close() })
	h.Service = svc
	h.since = h.faults()
	return h
}

// registered is plm's routes, auth keeping no link a test did not make.
func registered(t *testing.T, opts ...Option) (*harness, *authmock.Links) {
	t.Helper()
	return registeredWith(t, Config{}, opts...)
}

func registeredWith(t *testing.T, cfg Config, opts ...Option) (*harness, *authmock.Links) {
	t.Helper()
	links := authmock.NewLinks()
	return newHarnessOver(t, cfg, links, opts...), links
}

// instance is another instance on the harness's network.
func (h *harness) instance(t *testing.T) *servicetest.Instance {
	t.Helper()
	in := servicetest.New(t, h.mn, h.nodes...)
	h.nodes = append(h.nodes, in)
	return in
}

// found is once the routes' instance finds what serves id.
func (h *harness) found(t *testing.T, id protocol.ID) {
	t.Helper()
	require.Eventually(t, func() bool { return len(discovery.Find(h.in, id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond, "discovery never found %s", id)
}

// storing is storage on the network, found by the routes, keeping each content; it
// answers each one's cid.
func (h *harness) storing(t *testing.T, contents ...string) []string {
	t.Helper()
	in := h.instance(t)
	in.Start(t, service.CM, cmmock.New(settings.Defaults()).On(in.For(t, service.CM)))
	storagetest.Serve(t, in)
	h.found(t, storageclient.Protocol)

	assets := storageclient.New(h.instance(t))
	t.Cleanup(func() { assets.Close() })
	at, err := storageclient.NewAddress("shop", "prod", storageclient.AssetsBucket, "build")
	require.NoError(t, err)
	cids := make([]string, len(contents))
	for i, content := range contents {
		v, err := rpctest.Again(t, func() (storageclient.Version, error) {
			return assets.Put(t.Context(), at, fmt.Sprintf("content-%d", i), storageclient.Object{}, strings.NewReader(content))
		})
		require.NoError(t, err, "storage never took the content")
		require.NotEmpty(t, v.Record.RootCID)
		cids[i] = v.Record.RootCID
	}
	return cids
}

// do runs one request through the real mux and returns the recorder.
func (h *harness) do(t *testing.T, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	require.False(t, h.serve(w, r), "the response was cut")
	return w
}

// serve runs one request through the real mux, and says whether its handler cut the
// response, as net/http's server cuts it for a handler that aborts.
func (h *harness) serve(w http.ResponseWriter, r *http.Request) (cut bool) {
	defer func() {
		if p := recover(); p != nil {
			if p != http.ErrAbortHandler {
				panic(p)
			}
			cut = true
		}
	}()
	h.Handler().ServeHTTP(w, r)
	return false
}

// errComeBack is a 503 or a cut response: what an HTTP caller sends again.
var errComeBack = errors.New("503 or cut: come back")

// answer is r's answer, r sent again while it is a 503 or cut, as an HTTP caller
// does.
func (h *harness) answer(t *testing.T, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	var w *httptest.ResponseRecorder
	rpc.Retry{}.Do(t.Context(), func() error {
		sent := r.Clone(r.Context())
		if len(body) > 0 {
			sent.Body = io.NopCloser(bytes.NewReader(body))
		}
		w = httptest.NewRecorder()
		if h.serve(w, sent) || w.Code == http.StatusServiceUnavailable {
			return errComeBack
		}
		return nil
	})
	return w
}

// faulted is whether the network has faulted the harness since it was made.
func (h *harness) faulted() bool { return h.faults() != h.since }

// quiet asserts the routes logged no failure but the calls the network lost: on a
// harness the network carried intact, nothing at all.
func (h *harness) quiet(t *testing.T, faulted func() bool, msgAndArgs ...any) {
	t.Helper()
	if !faulted() {
		require.Empty(t, h.logs.joined(), msgAndArgs...)
		return
	}
	for _, line := range h.logs.all() {
		require.True(t, lostCall(line), "logged %q: %s", line, fmt.Sprint(msgAndArgs...))
	}
}

// lostCall is whether a logged line is a call the network lost, or one to a service
// whose node a cut kept discovery from knowing for a while: both are answered 503,
// to send again.
func lostCall(line string) bool {
	return strings.Contains(line, connect.CodeUnavailable.String()) || strings.Contains(line, errOutOfReach.msg) ||
		strings.Contains(line, service.ErrNoneRuns.Error())
}

// faults is how many faults the network has made between the harness's nodes. It
// only grows.
func (h *harness) faults() uint64 {
	var n uint64
	for i, a := range h.nodes {
		for _, b := range h.nodes[i+1:] {
			n += h.mn.Faulted(a.ID(), b.ID())
		}
	}
	return n
}

// maxRuns bounds untilIntact: a network that faults every run of a step this small is
// broken, not unlucky.
const maxRuns = 20

// untilIntact runs step on a harness fresh makes, each run a subtest of its own so the
// network faults it anew, until a run its network carried intact: no fault between
// the harness's nodes from the step's start to its end. faulted says whether the
// network has faulted the run so far; a step asserts exactly what an intact run
// answers, and what the contract promises a faulted one.
func untilIntact(t *testing.T, fresh func(t *testing.T) *harness, step func(t *testing.T, h *harness, faulted func() bool)) {
	t.Helper()
	for run := 1; run <= maxRuns; run++ {
		intact := false
		t.Run(fmt.Sprintf("run %d", run), func(t *testing.T) {
			h := fresh(t)
			before := h.faults()
			faulted := func() bool { return h.faults() != before }
			step(t, h, faulted)
			intact = !faulted()
		})
		if intact || t.Failed() {
			return
		}
	}
	t.Fatalf("the network faulted each of %d runs", maxRuns)
}

// answered asserts w is want, or a 503 for a call the network lost, which only a run
// the network faulted may answer.
func answered(t *testing.T, want int, w *httptest.ResponseRecorder, faulted func() bool) {
	t.Helper()
	if w.Code == http.StatusServiceUnavailable && faulted() {
		return
	}
	require.Equal(t, want, w.Code, w.Body.String())
}

func withBody(r *http.Request, body []byte) *http.Request {
	r.Body = http.NoBody
	if body != nil {
		r.Body = httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body)).Body
	}
	return r
}

func authed(method, path, token string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	if token != "" {
		r.Header.Set("Authorization", bearerPrefix+token)
	}
	return r
}

func bodyOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	b, err := io.ReadAll(w.Body)
	require.NoError(t, err)
	return string(b)
}
