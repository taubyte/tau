package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/git/repokey"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/rendezvous"
	authclient "github.com/taubyte/tau/services/auth/client"
	authmock "github.com/taubyte/tau/services/auth/mock"
	plmclient "github.com/taubyte/tau/services/plm/client"
	"github.com/taubyte/tau/services/plm/plmtest"
)

// The fixture is forge's door on an instance that reaches auth's links and plm's
// queue over the network, as forge does, with the git host, the clock and the log
// faked: the one thing outside the cloud, and what a test steps.

const (
	testProject = "proj-1"
	testSecret  = "s3cret"
	testRepoKey = "github.com/acme/pay"
	testSHA     = "1111111111111111111111111111111111111111"
	testKey     = "-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----"
)

// keep keeps a link's credentials in links: its hook's secret and the deploy key.
func keep(links *authmock.Links, project, repository, secret string) {
	links.KeepHookSecret(project, repository, &authv1.LinkHookSecret{Secret: []byte(secret)})
	links.KeepDeployKey(project, repository, testKey)
}

// fakeDeliveries stands in for the git host's answers: a delivery verifies when
// its test signature is one repository's secret, and is a ping when it names no
// ref.
type fakeDeliveries struct {
	verify func(hook Hook, header http.Header, body []byte) (Push, error)
}

const testSignatureHeader = "X-Test-Signature"

func (f *fakeDeliveries) Verify(hook Hook, header http.Header, body []byte) (Push, error) {
	if f.verify != nil {
		return f.verify(hook, header, body)
	}
	for _, repo := range hook.Repositories {
		if len(repo.Secret) == 0 || header.Get(testSignatureHeader) != string(repo.Secret) {
			continue
		}
		type pushBody struct{ Ref, After string }
		var p pushBody
		if err := json.Unmarshal(body, &p); err != nil {
			return Push{Repository: repo.Key}, fmt.Errorf("%w: %v", ErrMalformed, err)
		}
		if p.Ref == "" {
			return Push{Repository: repo.Key}, ErrNotAPush
		}
		return Push{Repository: repo.Key, Ref: p.Ref, Commit: p.After}, nil
	}
	return Push{}, fmt.Errorf("%w: wrong signature", ErrUnverified)
}

// fakeReader is a repository read with a deploy key: it reads every one, keeping
// which, and answers the heads set for it, unless err says it does not.
type fakeReader struct {
	mu    sync.Mutex
	read  []string
	heads map[string][]Push
	err   error
}

func (f *fakeReader) Heads(_ context.Context, key repokey.Key, deployKey string) ([]Push, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.read = append(f.read, key.String()+" "+deployKey)
	if f.err != nil {
		return nil, f.err
	}
	return append([]Push(nil), f.heads[key.String()]...), nil
}

// set makes repository's heads ref and commit pairs.
func (f *fakeReader) set(repository string, refCommits ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.heads == nil {
		f.heads = map[string][]Push{}
	}
	var heads []Push
	for i := 0; i+1 < len(refCommits); i += 2 {
		heads = append(heads, Push{Repository: repository, Ref: refCommits[i], Commit: refCommits[i+1]})
	}
	f.heads[repository] = heads
}

func (f *fakeReader) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeReader) reads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.read...)
}

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) Infof(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logs) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

type harness struct {
	*door
	links      *authmock.Links
	queue      *plmtest.Queue
	deliveries *fakeDeliveries
	reader     *fakeReader
	clock      *testClock
	logs       *logs

	cfg   Config
	parts parts
	mn    *peer.Mocknet
	in    *servicetest.Instance
	nodes []*servicetest.Instance
}

// newHarness is forge's door, testRepoKey linked to testProject and proven, its
// hook's secret and deploy key kept.
func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	links := authmock.NewLinks()
	links.Link(testProject, testRepoKey)
	keep(links, testProject, testRepoKey, testSecret)
	return newHarnessOver(t, cfg, links)
}

// newHarnessOver is forge's door on an instance whose auth keeps links and whose plm
// is a queue, each on an instance of its own, found by discovery.
func newHarnessOver(t *testing.T, cfg Config, links *authmock.Links) *harness {
	t.Helper()
	cfg, err := cfg.withDefaults()
	require.NoError(t, err)
	mn := peertest.Net(t)
	auth := servicetest.New(t, mn)
	auth.Start(t, service.Auth, links.On(auth.For(t, service.Auth)))
	plm := servicetest.New(t, mn, auth)
	queue := plmtest.Serve(t, plm)
	in := servicetest.New(t, mn, auth, plm)
	servicetest.Finds(t, in, authclient.Protocol, auth.ID())
	servicetest.Finds(t, in, plmclient.Protocol, plm.ID())
	p, also := reach(servicetest.As(in, Descriptor.Name))
	t.Cleanup(func() {
		for i := len(also) - 1; i >= 0; i-- {
			also[i].Close()
		}
	})
	h := &harness{
		links:      links,
		queue:      queue,
		deliveries: &fakeDeliveries{},
		reader:     &fakeReader{},
		clock:      &testClock{at: time.Unix(1700000000, 0).UTC()},
		logs:       &logs{},
		cfg:        cfg,
		mn:         mn,
		in:         in,
		nodes:      []*servicetest.Instance{auth, plm, in},
	}
	p.deliveries, p.reader, p.clock, p.log = h.deliveries, h.reader, h.clock, h.logs
	h.parts = p
	h.door = newDoor(cfg, p)
	return h
}

// hooked is the harness's door answering every project with hook, for what a door
// does with a hook auth cannot hand it.
func (h *harness) hooked(hook Hook) *fixed {
	f := &fixed{hook: hook}
	p := h.parts
	p.hooks = f
	h.door = newDoor(h.cfg, p)
	return f
}

// fixed is one hook for every project, counting the lookups.
type fixed struct {
	hook  Hook
	mu    sync.Mutex
	calls int
}

func (f *fixed) Hook(_ context.Context, project string) (Hook, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	hook := f.hook
	hook.Project = project
	return hook, nil
}

func (f *fixed) asked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// secret is the hook secret testRepoKey's link is kept with from now on; none is a
// link with no hook.
func (h *harness) secret(s string) {
	keep(h.links, testProject, testRepoKey, s)
}

// hookWith is testProject's hook, its one repository proven, kept with secret.
func hookWith(secret string) Hook {
	return Hook{Project: testProject, Repositories: []HookRepository{{Key: testRepoKey, Proven: true, Secret: []byte(secret)}}}
}

// lookups is how many times a project's hook was asked of auth.
func (h *harness) lookups() int {
	n := 0
	for _, a := range h.links.Asks() {
		if a.Project != "" && a.Repository == "" {
			n++
		}
	}
	return n
}

// lookedUp asserts a project's hook was asked of auth want times, while the network
// has carried every call; once it has lost one, the delivery it lost was delivered
// again and asked again.
func (h *harness) lookedUp(t *testing.T, faulted func() bool, want int, msgAndArgs ...any) {
	t.Helper()
	if !faulted() {
		require.Equal(t, want, h.lookups(), msgAndArgs...)
	}
}

// pushed is every push plm was handed.
func (h *harness) pushed() []plmtest.Push { return h.queue.Pushes() }

// forgeNode is another forge node on the harness's network, until it closes.
func (h *harness) forgeNode(t *testing.T) *rpc.Server {
	t.Helper()
	other := servicetest.New(t, h.mn, h.nodes...)
	h.nodes = append(h.nodes, other)
	srv, err := rpc.Listen(t.Context(), other.Host(), Protocol, http.NewServeMux())
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
	return srv
}

// peers is the forge nodes this one finds, waited for until there are n.
func (h *harness) peers(t *testing.T, n int) []rendezvous.Peer {
	t.Helper()
	require.Eventually(t, func() bool { return len(h.door.network.Peers()) == n }, 10*time.Second, 10*time.Millisecond,
		"this forge node never found %d", n)
	return h.door.network.Peers()
}

// do runs one request through the real mux and returns the recorder.
func (h *harness) do(t *testing.T, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, r)
	return w
}

var errRedeliver = errors.New("redeliver")

// answer is the door's answer to r as a git host has it: a 503, a question the door
// could not get answered, is delivered again, as a git host redelivers it, and no
// other answer is.
func (h *harness) answer(t *testing.T, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	var w *httptest.ResponseRecorder
	rpc.Retry{}.Do(t.Context(), func() error {
		sent := r.Clone(r.Context())
		sent.Body = io.NopCloser(bytes.NewReader(body))
		w = h.do(t, sent)
		if w.Code == http.StatusServiceUnavailable {
			return errRedeliver
		}
		return nil
	})
	return w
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
// the harness's nodes from the harness's making to the step's end, as a fault made
// while the harness was made outlasts it. faulted says whether the network has
// faulted the run so far; a step asserts exactly what an intact run answers, and
// what the contract promises a faulted one.
func untilIntact(t *testing.T, fresh func(t *testing.T) *harness, step func(t *testing.T, h *harness, faulted func() bool)) {
	t.Helper()
	for run := 1; run <= maxRuns; run++ {
		intact := false
		t.Run(fmt.Sprintf("run %d", run), func(t *testing.T) {
			h := fresh(t)
			faulted := func() bool { return h.faults() > 0 }
			step(t, h, faulted)
			intact = !faulted()
		})
		if intact || t.Failed() {
			return
		}
	}
	t.Fatalf("the network faulted each of %d runs", maxRuns)
}

// with is a fresh harness of cfg, for untilIntact.
func with(cfg Config) func(t *testing.T) *harness {
	return func(t *testing.T) *harness { return newHarness(t, cfg) }
}

// answered asserts w is want, or a 503, a question the door could not get answered,
// which only a run the network faulted may answer.
func answered(t *testing.T, want int, w *httptest.ResponseRecorder, faulted func() bool) {
	t.Helper()
	if w.Code == http.StatusServiceUnavailable && want != w.Code {
		require.True(t, faulted(), "answered 503 on a network that carried every call")
		return
	}
	require.Equal(t, want, w.Code)
}

// handed asserts plm was handed want, in order. On a run the network faulted, a push
// whose answer it lost was delivered again and is handed again, which plm's job id
// makes the same job: each push is then want's, each in want's order.
func (h *harness) handed(t *testing.T, faulted func() bool, want ...plmtest.Push) {
	t.Helper()
	got := h.pushed()
	if !faulted() {
		require.Equal(t, want, got)
		return
	}
	require.Equal(t, want, slices.Compact(got))
}

// pushBody is what the fake reads a push out of; no ref is a ping.
func pushBody(ref, after string) []byte {
	body, err := json.Marshal(map[string]any{"ref": ref, "after": after})
	if err != nil {
		panic(err)
	}
	return body
}

type webhookOpts struct {
	project     string
	contentType string
	signature   string
	body        []byte
	omitSig     bool
}

func webhookRequest(o webhookOpts) *http.Request {
	if o.project == "" {
		o.project = testProject
	}
	if o.contentType == "" {
		o.contentType = "application/json"
	}
	if o.body == nil {
		o.body = pushBody("refs/heads/main", testSHA)
	}
	if o.signature == "" && !o.omitSig {
		o.signature = testSecret
	}

	r := httptest.NewRequest(http.MethodPost, "/hook/"+o.project, strings.NewReader(string(o.body)))
	r.Header.Set("Content-Type", o.contentType)
	if o.signature != "" {
		r.Header.Set(testSignatureHeader, o.signature)
	}
	return r
}

func ping() webhookOpts { return webhookOpts{body: pushBody("", "")} }

func bodyOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	b, err := io.ReadAll(w.Body)
	require.NoError(t, err)
	return string(b)
}

var errDown = errors.New("down")

// errUnlinked is auth's answer for a link it no longer holds.
var errUnlinked = errors.New("orgs: not found")

// authDown is auth out of reach, as its links client hands it back.
var authDown = connect.NewError(connect.CodeUnavailable, errDown)
