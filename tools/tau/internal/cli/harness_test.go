package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samyfodil/musql/boost"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	forge "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/fake"
	"github.com/taubyte/tau/pkg/git/repokey"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	"github.com/taubyte/tau/pkg/proto/gen/tau/control/v1/controlv1connect"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/auth/txn"
	"github.com/taubyte/tau/services/builder/artifact"
	"github.com/taubyte/tau/tools/tau/internal/config"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var mintedID = regexp.MustCompile(`Qm[1-9A-HJ-NP-Za-km-z]{44}|[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}`)

const goodToken = "tok-good"

// forgeToken is the fake forge's good token: the one a forge sign-in hands
// back to the CLI.
var forgeToken = fake.New(fake.GitHubLike).TokenString()

// fakeBuild is a fake plm service: the routes ingress.go mounts, answering
// from memory, refusing any token but goodToken the way the real one does.
type fakeBuild struct {
	mu      sync.Mutex
	jobs    map[string]*plmv1.Job
	byProj  map[string][]string
	logs    map[string]string
	secrets map[string]map[string][]byte
	// hookSecrets and deployKeys are each link's credentials, as auth keeps them:
	// apart, by project and repository.
	hookSecrets map[string][]byte
	deployKeys  map[string]string
	fqdn        string
	calls       []string
	dropOnce    bool
	// failSecrets makes every secret write a 503.
	failSecrets bool
	// pushAfter counts down list calls; at zero, pushed runs (under mu).
	pushAfter int
	pushed    func()
	auth      *fakeAuth
	srv       *httptest.Server

	// orgs is auth's own orgs, projects and links, on a database of its own;
	// people is the users given their personal org.
	orgs   *orgs.Orgs
	tables *txn.DB
	people map[string]bool

	// certificateKey is the key the last certificate upload sent.
	certificateKey []byte

	// queued is what each manual build was handed.
	queued []string
	// finish is the status a queued job ends in; published is what a
	// deployment's compiled object reads back as.
	finish      plmv1.JobStatus
	endOnFollow bool
	published   map[string][]byte
	// live is the jobs still being built, whose logs are still being written.
	live map[string]*liveLog
	// runLogs is a run's own log, keyed "job/attempt", where a test gives one;
	// gone is the runs whose log was not kept.
	runLogs map[string]string
	gone    map[string]bool
	// planFails is the reason a push's plan fails with; empty plans it.
	planFails string
	// rerunOnDrop makes the job a dropped follow was reading run again: the
	// run it was on loses its log and the next one starts. refused is the runs
	// whose read is a 503, which with rerunOnDrop run again too.
	rerunOnDrop bool
	refused     map[string]bool
	// unnamed leaves X-Job-Attempt off a log response.
	unnamed bool
	// logQueries is the query of every log read, in order.
	logQueries []string
}

func newFakeBuild(t *testing.T) *fakeBuild {
	f := &fakeBuild{
		finish:    plmv1.JobStatus_JobStatusSuccess,
		published: map[string][]byte{},
		jobs: map[string]*plmv1.Job{
			"job-1":    {Id: "job-1", Status: plmv1.JobStatus_JobStatusSuccess, RepositoryKey: "github.com/acme/pay", Ref: "refs/heads/main", CommitSha: "0123456789abcdef0123", Timestamp: 1700000000, Attempt: 1, Environment: "prod", AssetCid: map[string]string{"res-a": "bafyA"}, Logs: map[string]string{"1": "bafylog"}},
			"job-live": {Id: "job-live", Status: plmv1.JobStatus_JobStatusClaimed, RepositoryKey: "github.com/acme/pay", Ref: "refs/heads/main", CommitSha: "0123456789abcdef0123", Timestamp: 1700000050, Attempt: 1, Environment: "prod"},
			"job-2":    {Id: "job-2", Status: plmv1.JobStatus_JobStatusFailed, RepositoryKey: "github.com/acme/cfg", Ref: "refs/heads/main", CommitSha: "fedcba", Timestamp: 1700000100, Attempt: 2, Environment: "prod"},
		},
		byProj:      map[string][]string{"proj-1": {"job-1", "job-2"}},
		logs:        map[string]string{"job-1": "step one\nstep two\n", "job-live": "step one\nstep two\n"},
		runLogs:     map[string]string{},
		gone:        map[string]bool{},
		refused:     map[string]bool{},
		secrets:     map[string]map[string][]byte{},
		hookSecrets: map[string][]byte{},
		deployKeys:  map[string]string{},
		fqdn:        "cloud.example",
	}
	f.auth = newFakeAuth(func() int64 { return time.Now().Unix() })
	db, err := replication.Open(t.Context(), filepath.Join(t.TempDir(), "auth.db"), replication.Leader(func() bool { return true }))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	fast, err := replication.Boost(db)
	require.NoError(t, err)
	t.Cleanup(func() { fast.Close() })
	f.tables = txn.New(fast, "projects", slices.Concat(orgs.Schema, orgs.LinkSchema)...)
	f.orgs = orgs.New(f.tables, wallClock{}, linkCreds{f})
	f.people = map[string]bool{}
	f.auth.orgs = f
	mux := http.NewServeMux()
	mux.Handle(authv1connect.NewSessionServiceHandler(f.auth))
	mux.Handle(authv1connect.NewUserServiceHandler(f.auth))
	orgs.NewServer(f.orgs, orgCallers{f}, raftsql.Leading{}).Mount(mux)
	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.calls = append(f.calls, r.Method+" "+r.URL.Path)
			f.mu.Unlock()
			if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); !ok || !f.auth.valid(tok) {
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
				return
			}
			h(w, r)
		}
	}
	denied := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
	}
	mux.HandleFunc("GET /jobs/{projectId}", authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.pushAfter > 0 {
			// A push lands once the waiting CLI has looked this many times.
			if f.pushAfter--; f.pushAfter == 0 {
				f.pushed()
			}
		}
		ids, ok := f.byProj[r.PathValue("projectId")]
		f.mu.Unlock()
		if !ok && !f.made(r.Context(), r.PathValue("projectId")) {
			denied(w)
			return
		}
		if ids == nil {
			ids = []string{}
		}
		json.NewEncoder(w).Encode(ids)
	}))
	mux.HandleFunc("GET /job/{jid}", authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		j, ok := f.jobs[r.PathValue("jid")]
		f.mu.Unlock()
		if !ok {
			denied(w)
			return
		}
		b, _ := protojson.MarshalOptions{UseProtoNames: true}.Marshal(j)
		w.Write(b)
	}))
	// THE LOG ROUTE SERVES ONE RUN, as the plm service's does: ?attempt=, or the
	// job's current run, named in X-Job-Attempt. An ended run's log is the one
	// it stored, and a run whose log was not kept is a 410.
	mux.HandleFunc("GET /job/{jid}/logs", authed(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("jid")
		f.mu.Lock()
		f.logQueries = append(f.logQueries, r.URL.RawQuery)
		live, j := f.live[id], f.jobs[id]
		var run int32
		var ended bool
		if j != nil {
			run, ended = currentRun(j), terminal(j)
		}
		f.mu.Unlock()
		if j == nil {
			denied(w)
			return
		}
		if asked, err := strconv.Atoi(r.URL.Query().Get("attempt")); err == nil {
			run = int32(asked)
		}
		attempt := strconv.Itoa(int(run))
		if live != nil && !live.over() {
			live.serve(w, r, attempt)
			return
		}
		f.mu.Lock()
		log, ok := f.runLogs[id+"/"+attempt]
		if !ok {
			log, ok = f.logs[id]
		}
		gone, refused, unnamed := f.gone[id+"/"+attempt], f.refused[id+"/"+attempt], f.unnamed
		from, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		// The drop is a run's: one with a log to cut.
		drop := f.dropOnce && from == 0 && ok
		if ok {
			f.dropOnce = false
		}
		if drop && f.rerunOnDrop {
			f.gone[id+"/"+attempt] = true
			j.Attempt = run + 1
		}
		if refused && f.rerunOnDrop {
			j.Attempt = run + 1
		}
		f.mu.Unlock()
		if refused {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{"error": "no plm node available"})
			return
		}
		if gone {
			w.Header().Set("X-Job-Attempt", attempt)
			w.WriteHeader(http.StatusGone)
			json.NewEncoder(w).Encode(map[string]string{"error": "this run's log was not kept"})
			return
		}
		if !ok && ended {
			// AN ENDED RUN WITH NO LOG KEPT is a 410, as the plm service answers it: a
			// plan's log is live only.
			w.Header().Set("X-Job-Attempt", attempt)
			w.WriteHeader(http.StatusGone)
			json.NewEncoder(w).Encode(map[string]string{"error": "this run's log was not kept"})
			return
		}
		if !ok {
			denied(w)
			return
		}
		if ended {
			log = "stored: " + log
		}
		events := eventsOf(log, min(from, len(log)))
		if ended && j.GetAttempt() == run {
			events = append(events, statusEvent(j.GetStatus(), int64(len(log))))
		}
		if drop {
			// Send the first event and half the next, then cut the connection
			// mid-stream.
			part := events[0]
			if len(events) > 1 {
				part += events[1][:len(events[1])/2]
			}
			hj, _ := w.(http.Hijacker)
			conn, buf, _ := hj.Hijack()
			buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/x-ndjson\r\nX-Job-Attempt: " + attempt + "\r\nTransfer-Encoding: chunked\r\n\r\n")
			buf.WriteString(strconv.FormatInt(int64(len(part)), 16) + "\r\n" + part + "\r\n")
			buf.Flush()
			conn.Close()
			return
		}
		if !unnamed {
			w.Header().Set("X-Job-Attempt", attempt)
		}
		io.WriteString(w, strings.Join(events, ""))
		// A FOLLOWED BUILD ENDS when its log does, as build's follow
		// returns when the build finishes.
		f.mu.Lock()
		if j := f.jobs[r.PathValue("jid")]; j != nil && f.endOnFollow && j.Status == plmv1.JobStatus_JobStatusClaimed {
			j.Status = plmv1.JobStatus_JobStatusSuccess
		}
		f.mu.Unlock()
	}))
	mux.HandleFunc("POST /cancel/{jid}", authed(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	mux.HandleFunc("POST /retry/{jid}", authed(func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("jid") == "busy" {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{"error": "busy"})
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	mux.Handle(controlv1connect.NewSecretServiceHandler(controlSecrets{f}))
	mux.Handle(controlv1connect.NewDeploymentServiceHandler(controlDeployments{f}))
	mux.Handle(controlv1connect.NewDomainServiceHandler(controlDomains{f}))
	mux.Handle(controlv1connect.NewCertificateServiceHandler(controlCertificates{f}))
	mux.HandleFunc("GET /cloud", authed(func(w http.ResponseWriter, r *http.Request) {
		if f.fqdn == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{"error": "this plm node was given no cloud fqdn"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"fqdn": f.fqdn})
	}))
	queue := func(w http.ResponseWriter, what string) {
		f.mu.Lock()
		// A PUSH IS A PLAN, which queues one job per environment the commit feeds:
		// here one, which is where the build and its log are.
		id := "job-" + strconv.Itoa(len(f.queued)+3)
		built := id + "-prod"
		f.queued = append(f.queued, what)
		f.jobs[id] = &plmv1.Job{Id: id, Status: plmv1.JobStatus_JobStatusSuccess, Timestamp: 1700000300, Attempt: 1, Children: []string{built}}
		if f.planFails != "" {
			f.jobs[id].Status, f.jobs[id].Children, f.jobs[id].Reason = plmv1.JobStatus_JobStatusFailed, nil, f.planFails
		}
		f.jobs[built] = &plmv1.Job{Id: built, Status: f.finish, Timestamp: 1700000300, Attempt: 1, Environment: "prod", Logs: map[string]string{"1": "bafylog"}}
		f.logs[built] = "built " + what + "\n"
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]string{"job_id": id})
	}
	mux.HandleFunc("POST /build/{projectId}", authed(func(w http.ResponseWriter, r *http.Request) {
		type pushBody struct {
			Repository string `json:"repository_key"`
			Ref        string `json:"ref"`
			Commit     string `json:"commit_sha"`
		}
		var body pushBody
		json.NewDecoder(r.Body).Decode(&body)
		if body.Ref == "refs/heads/unlinked" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]string{"error": body.Repository + " is not linked to this project"})
			return
		}
		queue(w, r.PathValue("projectId")+" "+body.Repository+" "+body.Ref+" "+body.Commit)
	}))
	mux.HandleFunc("GET /job/{jid}/logs/{key}", authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		log, ok := f.runLogs[r.PathValue("jid")+"/"+strings.TrimLeft(r.PathValue("key"), "0")]
		if !ok {
			log, ok = f.logs[r.PathValue("jid")]
		}
		f.mu.Unlock()
		if !ok {
			denied(w)
			return
		}
		io.WriteString(w, strings.Join(eventsOf("stored: "+log, 0), ""))
	}))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// addJob makes a job appear, as a push would.
func (f *fakeBuild) addJob(project, id, log string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addJobLocked(project, id, log)
}

// pushLater makes a job appear on the second list after this — after a
// waiting deploy has taken its snapshot of what already existed.
func (f *fakeBuild) pushLater(project, id, log string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushAfter = 2
	f.pushed = func() { f.addJobLocked(project, id, log) }
}

func (f *fakeBuild) addJobLocked(project, id, log string) {
	f.jobs[id] = &plmv1.Job{Id: id, Status: plmv1.JobStatus_JobStatusClaimed, Timestamp: 1700000200, Attempt: 1, Environment: "prod"}
	f.byProj[project] = append(f.byProj[project], id)
	f.logs[id] = log
}

// liveLog is a running job's log the way the plm service serves it: a
// follow is held open and sent each line as it is written until the job ends,
// and a snapshot is what is there now.
type liveLog struct {
	f     *fakeBuild
	id    string
	mu    sync.Mutex
	text  string
	grew  chan struct{}
	ended bool
	// attached closes when a follower first reads the log.
	attached chan struct{}
	attach   sync.Once
}

// building puts a running job on the fake whose log so far is first.
func (f *fakeBuild) building(t *testing.T, id, first string) *liveLog {
	l := &liveLog{f: f, id: id, text: first, grew: make(chan struct{}), attached: make(chan struct{})}
	f.mu.Lock()
	f.jobs[id] = &plmv1.Job{Id: id, Status: plmv1.JobStatus_JobStatusClaimed, Timestamp: 1700000400, Attempt: 1, Environment: "prod"}
	if f.live == nil {
		f.live = map[string]*liveLog{}
	}
	f.live[id] = l
	f.mu.Unlock()
	// After newFrontend's, so the job ends before the server waits on a follow.
	t.Cleanup(l.end)
	return l
}

// queuedJob puts a job on the fake that no node has started: a follow of it is
// held open until it does, and a snapshot of it is empty.
func (f *fakeBuild) queuedJob(t *testing.T, id string) *liveLog {
	l := f.building(t, id, "")
	f.mu.Lock()
	f.jobs[id].Status, f.jobs[id].Attempt = plmv1.JobStatus_JobStatusOpen, 0
	f.mu.Unlock()
	return l
}

// start is a queued job being claimed and printing its first line.
func (l *liveLog) start(first string) {
	l.f.mu.Lock()
	l.f.jobs[l.id].Status, l.f.jobs[l.id].Attempt = plmv1.JobStatus_JobStatusClaimed, 1
	l.f.mu.Unlock()
	l.say(first)
}

// currentRun is the run a log read is about when it names none, as the
// plm service decides it: the one claimed or last run, or a queued job's next.
func currentRun(j *plmv1.Job) int32 {
	if j.GetStatus() == plmv1.JobStatus_JobStatusOpen || j.GetAttempt() == 0 {
		return j.GetAttempt() + 1
	}
	return j.GetAttempt()
}

// over is whether the job has ended, after which its log is the stored one.
func (l *liveLog) over() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ended
}

func (l *liveLog) say(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text += line
	close(l.grew)
	l.grew = make(chan struct{})
}

// end is the job finishing: a follow of it ends, and its log is the stored one.
// The record and the stored log are written before the log ends, so a read
// that finds it over finds them.
func (l *liveLog) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return
	}
	l.f.mu.Lock()
	l.f.jobs[l.id].Status = plmv1.JobStatus_JobStatusSuccess
	l.f.jobs[l.id].Logs = map[string]string{"1": "bafylog"}
	l.f.logs[l.id] = l.text
	l.f.mu.Unlock()
	l.ended = true
	close(l.grew)
}

func (l *liveLog) serve(w http.ResponseWriter, r *http.Request, attempt string) {
	from, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	snapshot := r.URL.Query().Get("snapshot") == "true"
	// The response opens before the first event, as the plm service's does.
	w.Header().Set("X-Job-Attempt", attempt)
	w.(http.Flusher).Flush()
	if !snapshot {
		l.attach.Do(func() { close(l.attached) })
	}
	for {
		l.mu.Lock()
		text, grew, ended := l.text, l.grew, l.ended
		l.mu.Unlock()
		if from < len(text) {
			io.WriteString(w, strings.Join(eventsOf(text, from), ""))
			w.(http.Flusher).Flush()
			from = len(text)
		}
		if snapshot || ended {
			return
		}
		select {
		case <-grew:
		case <-r.Context().Done():
			return
		}
	}
}

// prompter answers from a script, in order, and records what it was asked.
type prompter struct {
	answers []string
	asked   []string
	err     error
}

func (p *prompter) next(title string) (string, error) {
	p.asked = append(p.asked, title)
	if p.err != nil {
		return "", p.err
	}
	if len(p.answers) == 0 {
		return "", errors.New("prompter: no answer scripted for " + title)
	}
	a := p.answers[0]
	p.answers = p.answers[1:]
	return a, nil
}

func (p *prompter) Input(title, _ string, validate func(string) error) (string, error) {
	a, err := p.next(title)
	if err == nil && validate != nil {
		if verr := validate(a); verr != nil {
			return "", verr
		}
	}
	return a, err
}
func (p *prompter) Secret(title, _ string) (string, error) { return p.next(title) }
func (p *prompter) Confirm(title string) (bool, error) {
	a, err := p.next(title)
	return a == "yes", err
}
func (p *prompter) Select(title string, options []string) (string, error) {
	a, err := p.next(title)
	if err == nil && !contains(options, a) {
		return "", errors.New("not an option: " + a)
	}
	return a, err
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if x == y {
			return true
		}
	}
	return false
}

// drive runs a bubbletea model the way a Program does — Init, then each
// command's message back into Update — without a terminal. Spinner ticks are
// dropped (they only animate), so the loop ends when the model quits or runs
// out of work.
func drive(m tea.Model, _ bool) (tea.Model, error) {
	queue := []tea.Cmd{m.Init(), func() tea.Msg { return tea.WindowSizeMsg{Width: 80, Height: 24} }}
	for steps := 0; len(queue) > 0 && steps < 1000; steps++ {
		cmd := queue[0]
		queue = queue[1:]
		if cmd == nil {
			continue
		}
		msg := cmd()
		switch msg := msg.(type) {
		case tea.QuitMsg:
			return m, nil
		case tea.BatchMsg:
			queue = append(queue, msg...)
			continue
		case spinner.TickMsg:
			continue
		}
		var next tea.Cmd
		m, next = m.Update(msg)
		queue = append(queue, next)
	}
	return m, nil
}

type run struct {
	code   int
	stdout string
	stderr string
}

type tester struct {
	t           *testing.T
	forges      *forge.Registry
	f           *fakeBuild
	dir         string
	interactive bool
	prompter    *prompter
	stdin       string
	browse      func(string) error
	engine      artifact.Engine
}

func newTester(t *testing.T) *tester {
	t.Setenv(config.EnvPath, filepath.Join(t.TempDir(), "tau", "config.yaml"))
	t.Setenv(config.EnvToken, "")
	t.Setenv(config.EnvCloud, "")
	t.Setenv("TAU_PROFILE", "")
	t.Setenv("TAU_PROJECT", "")
	return &tester{t: t, f: newFakeBuild(t), dir: t.TempDir(), prompter: &prompter{}}
}

func (x *tester) env(stdout, stderr io.Writer) Env {
	return Env{
		Stdin: strings.NewReader(x.stdin), Stdout: stdout, Stderr: stderr,
		Interactive: x.interactive, Prompter: x.prompter, HTTP: x.f.srv.Client(), Program: drive,
		Forges: x.forges, Browse: x.browse, Engine: x.engine,
	}
}

func (x *tester) run(args ...string) run {
	x.t.Helper()
	var out, errs bytes.Buffer
	code := Run(x.env(&out, &errs), args)
	return run{code: code, stdout: out.String(), stderr: errs.String()}
}

// start runs the CLI in the background with stdout going to out, and hands
// back its exit code once it has one.
func (x *tester) start(out io.Writer, args ...string) <-chan int {
	return x.startWith(out, io.Discard, args...)
}

// startWith is start with stderr going to errs.
func (x *tester) startWith(out, errs io.Writer, args ...string) <-chan int {
	exited := make(chan int, 1)
	env := x.env(out, errs)
	go func() { exited <- Run(env, args) }()
	return exited
}

// syncBuffer is a stdout a test reads while the CLI is still writing it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (x *tester) ok(args ...string) string {
	x.t.Helper()
	r := x.run(args...)
	require.Equal(x.t, 0, r.code, "stdout: %s\nstderr: %s", r.stdout, r.stderr)
	return r.stdout
}

func (x *tester) login() {
	x.t.Helper()
	x.ok("login", "--cloud", "test.example", "--auth", x.f.srv.URL, "--plm", x.f.srv.URL, "--control", x.f.srv.URL, "--token", goodToken)
}

func (x *tester) link(project string) {
	x.t.Helper()
	require.NoError(x.t, config.WriteLink(x.dir, config.Link{ProjectID: project, Name: "dev/default/shop", Repositories: []string{"github.com/acme/cfg", "github.com/acme/pay"}}))
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// linkCreds is where auth keeps a link's credentials: each pair under its id, its
// hook secret and its deploy key each apart.
type linkCreds struct{ f *fakeBuild }

func linkKey(project, repository, id string) string { return project + " " + repository + " " + id }

func (c linkCreds) Keep(_ context.Context, project, repository, id string, hookSecret []byte, deployKey string) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if c.f.failSecrets {
		return errors.New("auth's credentials are not kept")
	}
	c.f.hookSecrets[linkKey(project, repository, id)] = hookSecret
	c.f.deployKeys[linkKey(project, repository, id)] = deployKey
	return nil
}

func (c linkCreds) Drop(ctx context.Context, project, repository, id string) error {
	c.f.mu.Lock()
	delete(c.f.hookSecrets, linkKey(project, repository, id))
	c.f.mu.Unlock()
	return c.DropDeployKey(ctx, project, repository, id)
}

func (c linkCreds) DropDeployKey(_ context.Context, project, repository, id string) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	delete(c.f.deployKeys, linkKey(project, repository, id))
	return nil
}

func (c linkCreds) HookSecret(_ context.Context, project, repository, id string) ([]byte, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	s, ok := c.f.hookSecrets[linkKey(project, repository, id)]
	if !ok {
		return nil, orgs.ErrNoCredentials
	}
	return s, nil
}

func (c linkCreds) DeployKey(_ context.Context, project, repository, id string) (string, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	k, ok := c.f.deployKeys[linkKey(project, repository, id)]
	if !ok {
		return "", orgs.ErrNoCredentials
	}
	return k, nil
}

// hookSecret is the hook secret a link serves with, as auth keeps it; nil when it
// keeps none.
func (f *fakeBuild) hookSecret(project string, repository repokey.Key) []byte {
	rec, err := f.orgs.HookSecret(context.Background(), project, repository.String(), "")
	if err != nil {
		return nil
	}
	return rec.GetSecret()
}

// deployKey is the deploy key a link serves with, as auth keeps it; empty when it
// keeps none.
func (f *fakeBuild) deployKey(project string, repository repokey.Key) string {
	rec, err := f.orgs.DeployKey(context.Background(), project, repository.String(), "")
	if err != nil {
		return ""
	}
	return rec.GetKey()
}

// kept is how many hook secrets and deploy keys auth keeps for a link, of every
// pair it names.
func (f *fakeBuild) kept(project string, repository repokey.Key) (hookSecrets, deployKeys int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prefix := linkKey(project, repository.String(), "")
	for k := range f.hookSecrets {
		if strings.HasPrefix(k, prefix) {
			hookSecrets++
		}
	}
	for k := range f.deployKeys {
		if strings.HasPrefix(k, prefix) {
			deployKeys++
		}
	}
	return hookSecrets, deployKeys
}

// relinkOf is the relink project's link of repository waits on; empty when none
// does.
func (f *fakeBuild) relinkOf(project string, repository repokey.Key) string {
	ls, err := f.orgs.LinksOf(context.Background(), project, repository.String())
	if err != nil || len(ls) == 0 {
		return ""
	}
	return ls[0].Relink
}

// someone is the user signed in, who made the tester's projects.
func (f *fakeBuild) someone() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for u := range f.people {
		return u
	}
	return ""
}

// linksOf is every repository of project auth keeps a credential for.
func (f *fakeBuild) linksOf(project string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, k := range slices.Concat(slices.Collect(maps.Keys(f.hookSecrets)), slices.Collect(maps.Keys(f.deployKeys))) {
		p, rest, _ := strings.Cut(k, " ")
		if repository, _, _ := strings.Cut(rest, " "); p == project && !slices.Contains(out, repository) {
			out = append(out, repository)
		}
	}
	slices.Sort(out)
	return out
}

// made is whether auth holds the project, which a fake plm knows with no jobs.
func (f *fakeBuild) made(ctx context.Context, project string) bool {
	var n int
	return f.tables.QueryRow(ctx, `SELECT count(*) FROM projects WHERE id = ?`, project).Scan(&n) == nil && n > 0
}

// personal makes u's personal org, as signing up does.
func (f *fakeBuild) personal(ctx context.Context, u *authv1.User) error {
	f.mu.Lock()
	known := f.people[u.GetId()]
	f.people[u.GetId()] = true
	f.mu.Unlock()
	if known {
		return nil
	}
	return f.tables.Write(ctx, func(tx *boost.Tx) error { return f.orgs.InsertPersonal(ctx, tx, u.GetId(), u.GetName()) })
}

// orgCallers is who an orgs call comes from, as the fake's sessions say, each user
// given their personal org the first time, as signing up does.
type orgCallers struct{ f *fakeBuild }

func (c orgCallers) Caller(ctx context.Context, h http.Header) (string, error) {
	c.f.auth.mu.Lock()
	s, _, err := c.f.auth.caller(h)
	c.f.auth.mu.Unlock()
	if err != nil {
		return "", err
	}
	return s.user.GetId(), c.f.personal(ctx, s.user)
}

// golden compares got against testdata/name.golden, rewriting it under -update.
func golden(t *testing.T, name, got string) {
	t.Helper()
	// Minted ids differ per project; the shape around them is what is pinned.
	got = mintedID.ReplaceAllString(got, "<id>")
	path := filepath.Join("testdata", name+".golden")
	if *update {
		require.NoError(t, os.MkdirAll("testdata", 0o755))
		require.NoError(t, os.WriteFile(path, []byte(got), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "run with -update to create it")
	require.Equal(t, string(want), got)
}

// eventsOf is text as the plm service serves a run's log from byte from: an event per
// line, one JSON object per line, each carrying the offset after it.
func eventsOf(text string, from int) []string {
	var out []string
	for at := from; at < len(text); {
		end := len(text)
		if i := strings.IndexByte(text[at:], '\n'); i >= 0 {
			end = at + i + 1
		}
		raw, _ := protojson.Marshal(&plmv1.Job_Event{Kind: &plmv1.Job_Event_Message{Message: strings.TrimSuffix(text[at:end], "\n")}, Offset: int64(end)})
		out = append(out, string(raw)+"\n")
		at = end
	}
	return out
}

// statusEvent is the status a run's log ends the job in.
func statusEvent(st plmv1.JobStatus, offset int64) string {
	raw, _ := protojson.Marshal(&plmv1.Job_Event{Kind: &plmv1.Job_Event_Status{Status: st}, Offset: offset})
	return string(raw) + "\n"
}
