package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/git/repokey"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/rendezvous"
	authmock "github.com/taubyte/tau/services/auth/mock"
)

// The fixture is fakes and an httptest recorder: no libp2p host, listener or
// port.

const (
	testProject = "proj-1"
	testSecret  = "s3cret"
	testRepoKey = "github.com/acme/pay"
	testJobID   = "9913daff5bd6d6b306ccef31848fe940e88a62ca8b8187435af49c5d6ee39277"
	testSHA     = "1111111111111111111111111111111111111111"
	testKey     = "-----BEGIN OPENSSH PRIVATE KEY-----\ntest\n-----END OPENSSH PRIVATE KEY-----"
)

// fakeHooks answers testProject's hook, its one repository proven, unless get says
// otherwise, and counts the lookups.
type fakeHooks struct {
	mu    sync.Mutex
	calls int
	get   func(project string) (Hook, error)
}

func (f *fakeHooks) Hook(_ context.Context, project string) (Hook, error) {
	f.mu.Lock()
	f.calls++
	get := f.get
	f.mu.Unlock()
	if get != nil {
		return get(project)
	}
	if project != testProject {
		return Hook{}, fmt.Errorf("%w: %s", ErrNoHook, project)
	}
	return hookWith(testSecret), nil
}

func (f *fakeHooks) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func hookWith(secret string) Hook {
	return Hook{Project: testProject, Repositories: []HookRepository{{Key: testRepoKey, Proven: true, Secret: []byte(secret)}}}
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

type enqueued struct {
	repositoryKey string
	ref           string
	commitSHA     string
}

// fakeQueue is plm's queue: it takes every push unless enqueue says otherwise.
type fakeQueue struct {
	mu      sync.Mutex
	sent    []enqueued
	ctx     context.Context
	enqueue func(key, ref, sha string) (string, error)
}

func (f *fakeQueue) Enqueue(ctx context.Context, key, ref, sha string) (string, error) {
	f.mu.Lock()
	f.sent = append(f.sent, enqueued{key, ref, sha})
	f.ctx = ctx
	enqueue := f.enqueue
	f.mu.Unlock()
	if enqueue != nil {
		return enqueue(key, ref, sha)
	}
	return testJobID, nil
}

func (f *fakeQueue) enqueues() []enqueued {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]enqueued(nil), f.sent...)
}

func (f *fakeQueue) lastContext() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctx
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

// networkOf is a network of the peers named, this node the first.
type networkOf []string

func (f networkOf) Self() string { return f[0] }

func (f networkOf) Peers() []rendezvous.Peer {
	out := make([]rendezvous.Peer, 0, len(f))
	for _, id := range f {
		out = append(out, rendezvous.Peer{ID: id, Accepts: true})
	}
	return out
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
	hooks      *fakeHooks
	links      *authmock.Links
	deliveries *fakeDeliveries
	reader     *fakeReader
	queue      *fakeQueue
	clock      *testClock
	logs       *logs
}

// newHarness is a door over fakes, testRepoKey linked to testProject pending, with
// its deploy key kept.
func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	cfg, err := cfg.withDefaults()
	require.NoError(t, err)
	links := authmock.NewLinks()
	links.Pending(testProject, testRepoKey)
	links.Keep(testProject, testRepoKey, &authv1.LinkCredentials{HookSecret: []byte(testSecret), DeployKey: testKey})
	h := &harness{
		hooks:      &fakeHooks{},
		links:      links,
		deliveries: &fakeDeliveries{},
		reader:     &fakeReader{},
		queue:      &fakeQueue{},
		clock:      &testClock{at: time.Unix(1700000000, 0).UTC()},
		logs:       &logs{},
	}
	h.door = newDoor(cfg, parts{
		hooks:      h.hooks,
		links:      h.links,
		deliveries: h.deliveries,
		reader:     h.reader,
		queue:      h.queue,
		network:    networkOf{"self"},
		clock:      h.clock,
		log:        h.logs,
	})
	return h
}

// do runs one request through the real mux and returns the recorder.
func (h *harness) do(t *testing.T, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, r)
	return w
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
