package ingress

import (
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
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	authService "github.com/taubyte/tau/services/auth"
	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/auth/orgs"
	settings "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	plmclient "github.com/taubyte/tau/services/plm/client"
	"github.com/taubyte/tau/services/storage"
	storageclient "github.com/taubyte/tau/services/storage/client"
	vault "github.com/taubyte/tau/services/vault/client"
	"github.com/taubyte/tau/services/vault/vaulttest"
)

// The fixture is plm's routes on an instance reaching auth over the network as plm
// does, with plm's own jobs faked, and the vault, cm, storage and manifests started
// on the network by the tests that reach them.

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

// newHarness is plm's routes, auth linking testRepoKey to testProject, proven and
// owned by testUser, whose token is testToken.
func newHarness(t *testing.T, cfg Config, opts ...Option) *harness {
	t.Helper()
	links := authmock.NewLinks()
	links.Link(testProject, testRepoKey)
	links.Grant(testProject, testUser, orgs.Owner)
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
	h.found(t, authService.Protocol)
	svc, err := New(servicetest.As(in, plmclient.Descriptor.Name), cfg, h.jobs,
		append([]Option{WithClock(h.clock.now), WithLogger(h.logs.write)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { svc.Close() })
	h.Service = svc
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
	require.Eventually(t, func() bool { return len(h.in.Find(id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond, "discovery never found %s", id)
}

// vaulted is a vault on the network, found by the routes.
func (h *harness) vaulted(t *testing.T) *vaulttest.Vault {
	t.Helper()
	v := vaulttest.Serve(t, h.instance(t))
	h.found(t, vault.Protocol)
	return v
}

// claiming is cm on the network, found by the routes, signing domain claims.
func (h *harness) claiming(t *testing.T) *cmmock.CM {
	t.Helper()
	in := h.instance(t)
	c := cmmock.New(settings.Defaults())
	in.Start(t, service.CM, c.On(in.For(t, service.CM)))
	h.found(t, settings.Protocol)
	return c
}

// storing is storage on the network, found by the routes, keeping each content; it
// answers each one's cid.
func (h *harness) storing(t *testing.T, contents ...string) []string {
	t.Helper()
	in := h.instance(t)
	in.Start(t, service.CM, cmmock.New(settings.Defaults()).On(in.For(t, service.CM)))
	st, err := storage.New(in.For(t, storage.Descriptor.Name))
	require.NoError(t, err)
	in.Start(t, storage.Descriptor.Name, st)
	h.found(t, storage.Protocol)

	assets := storageclient.StoreOn(servicetest.As(h.instance(t), "builder"))
	t.Cleanup(func() { assets.Close() })
	at, err := storageclient.NewAddress("shop", "prod", storageclient.AssetsBucket, "build")
	require.NoError(t, err)
	cids := make([]string, len(contents))
	for i, content := range contents {
		require.Eventually(t, func() bool {
			v, err := assets.Put(t.Context(), at, fmt.Sprintf("content-%d", i), storageclient.Object{}, strings.NewReader(content))
			cids[i] = v.Record.RootCID
			return err == nil && cids[i] != ""
		}, 30*time.Second, 50*time.Millisecond, "storage never took the content")
	}
	return cids
}

// publishing is manifests on the network, found by the routes, holding what each
// "project/environment" was published with.
func (h *harness) publishing(t *testing.T, deployments map[string]string) {
	t.Helper()
	r := manifeststest.Serve(t, h.instance(t))
	h.found(t, manifests.Protocol)
	for at, compiled := range deployments {
		project, environment, _ := strings.Cut(at, "/")
		r.Publish(t, manifests.Publication{Project: project, Environment: environment, Revision: 1, Compiled: []byte(compiled)})
	}
}

// do runs one request through the real mux and returns the recorder.
func (h *harness) do(t *testing.T, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.Handler().ServeHTTP(w, r)
	return w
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
