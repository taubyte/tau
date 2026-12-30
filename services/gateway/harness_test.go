package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/invoke"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	gatewayclient "github.com/taubyte/tau/services/gateway/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
	worker "github.com/taubyte/tau/services/worker/client"
	"github.com/taubyte/tau/services/worker/workertest"
)

// harness is a gateway on a network: a real manifests holding a project compiled by
// tcc, a worker that records what it was asked to run, and cm, each on an
// instance of its own and found by discovery, and the worker beside the gateway
// saying where a build's artifact is. A hand-built fixture would keep passing on
// the day the compiler produced something else.
type harness struct {
	Gateway *Service
	Reg     *manifeststest.Register
	Workers *recordingWorkers
	// Full is the worker with no room setup.full advises first, nil without it.
	Full *recordingWorkers
	// Placement is what setup.full advises from, nil without it; workers and full
	// are the peers Workers and Full answer on.
	Placement     *placementtest.Placement
	workers, full libp2ppeer.ID
	CM            *cmmock.CM
	clock         *fakeClock

	mn       *taupeer.Mocknet
	nodes    []*servicetest.Instance
	in       *servicetest.Instance
	revision uint64

	// tapes is what a test reads back of what was asked and done: the workers', cm's,
	// and the meter's and the log's when the test keeps them.
	tapes []tape
	asks  *asks
	watch faultWatch
}

// tape is a record a test reads back. What a request the network failed left on it
// is let go before the request is sent again, so the test reads what the request
// that answered did.
type tape interface {
	// mark is how far each of its records reaches.
	mark() []int
	// rewind lets go of everything after mark.
	rewind(mark []int)
}

// faults is how many faults the network has made between any two of h's nodes so
// far. It only grows.
func (h *harness) faults() uint64 {
	var n uint64
	for i, a := range h.nodes {
		for _, b := range h.nodes[i+1:] {
			n += h.mn.Faulted(a.ID(), b.ID())
		}
	}
	return n
}

// errSendAgain is a 503 the network made, which a client that honours a 503 sends
// again.
var errSendAgain = errors.New("the network failed the request, and it is sent again")

// heal is how far past the moment it was made a fault reaches. A cut lasts up to a
// second and is counted once, as it begins; the nodes it took apart are held back by
// discovery until they connect again, and the sessions it reset are read through
// once more after it. A call made in that time can fail with no fault of its own.
const heal = 3 * time.Second

// faultWatch is when the network last made a fault between a set of nodes, as far
// as it has been looked at.
type faultWatch struct {
	mu    sync.Mutex
	count uint64
	at    time.Time
}

// look is when the count last changed, now if it changed since the last look.
func (f *faultWatch) look(count uint64) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	if count != f.count {
		f.count, f.at = count, time.Now()
	}
	return f.at
}

// resend runs send again, pausing as a node's clients do, while a run says it may
// have been the network's and the network made a fault between two of h's nodes as
// it ran or in the heal before it. Before each run, what the runs before it left on
// h's tapes is let go. It is errSendAgain when no run was left intact before the
// retry ran out.
func (h *harness) resend(t testing.TB, send func() bool) error {
	t.Helper()
	marks := make([][]int, len(h.tapes))
	for i, tp := range h.tapes {
		marks[i] = tp.mark()
	}
	return rpc.Retry{}.Do(t.Context(), func() error {
		for i, tp := range h.tapes {
			tp.rewind(marks[i])
		}
		start := time.Now()
		last := h.watch.look(h.faults())
		if send() && (h.watch.look(h.faults()) != last || start.Sub(last) < heal) {
			return errSendAgain
		}
		return nil
	})
}

// again is what send answers, as a client that honours a 503 has it: sent again
// while the answer is a 503 and the network made a fault as resend says. A 503
// with no fault beside it is the gateway's answer, and so is any other status.
func again[T any](t testing.TB, h *harness, send func() (T, int)) T {
	t.Helper()
	var answer T
	h.resend(t, func() bool {
		var status int
		answer, status = send()
		return status == http.StatusServiceUnavailable
	})
	return answer
}

// errUnavailable is a step answered with a 503.
var errUnavailable = errors.New("the gateway could not serve it now")

// intact runs step until a run the network made no fault in: a step whose every
// part must be carried whole, a stream read to its end. A run the network faulted
// may fail only as a fault makes it fail, which step returns as its error, and
// requires everything else; the run left intact must not fail.
func (h *harness) intact(t testing.TB, step func() error) {
	t.Helper()
	var err error
	require.NoError(t, h.resend(t, func() bool {
		err = step()
		return true
	}), "no run was left intact by the network")
	require.NoError(t, err)
}

// outcome is what a call answered, or why it answered nothing.
type outcome[T any] struct {
	v   T
	err error
}

// called is what call answers, made again as again says while its failure is one
// the gateway tells a client to come back for.
func called[T any](t testing.TB, h *harness, call func() (T, error)) (T, error) {
	t.Helper()
	got := again(t, h, func() (outcome[T], int) {
		v, err := call()
		return outcome[T]{v, err}, statusOf(err)
	})
	return got.v, got.err
}

// statusOf is what a client is told of err, 200 for none.
func statusOf(err error) int {
	if err == nil {
		return http.StatusOK
	}
	return statusFor(err)
}

// asks is what cm was asked, as a tape. cm's mock keeps every ask, so what a request
// the network failed asked it is passed over, not let go.
type asks struct {
	cm   *cmmock.CM
	mu   sync.Mutex
	kept []string
	read int
}

// sync keeps what cm was asked since it was last read. a.mu is held.
func (a *asks) sync() {
	all := a.cm.Asked()
	a.kept = append(a.kept, all[a.read:]...)
	a.read = len(all)
}

func (a *asks) mark() []int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sync()
	return []int{len(a.kept)}
}

func (a *asks) rewind(mark []int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kept = a.kept[:mark[0]]
	a.read = len(a.cm.Asked())
}

// asked is what cm was asked, in order, by the requests that answered.
func (h *harness) asked() []string {
	h.asks.mu.Lock()
	defer h.asks.mu.Unlock()
	h.asks.sync()
	return slices.Clone(h.asks.kept)
}

// answered is the gateway's answer to the request made, sent again as again says.
func (h *harness) answered(t testing.TB, request func() *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	return again(t, h, func() (*httptest.ResponseRecorder, int) {
		w := httptest.NewRecorder()
		h.Gateway.Handler().ServeHTTP(w, request())
		return w, w.Code
	})
}

// setup is what a test changes about a gateway before it starts: what it accounts
// to, where it logs, and whether its cloud issues certificates.
type setup struct {
	meter   Meter
	logger  Logger
	issuing bool
	// full puts a worker with no room ahead of the harness's own in placement's
	// advice, as Full.
	full bool
}

// placed is where the harness's deployment sits in a cloud whose zone is cloud.
func placed(cloud string) specs.Place {
	return specs.Place{Deployment: "k3x9q2mf", Cloud: cloud}
}

// hosts is the fixture's own names, which is what a publisher would hand the
// manifests: a generated one completed in placed's place, as a deploy does.
func hostsOf(t testing.TB, p *specs.Project, cloud string) []string {
	t.Helper()
	var out []string
	for _, h := range p.Hosts() {
		if name := h.In(placed(cloud)); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func newHarness(t testing.TB, cfg Config) *harness {
	t.Helper()
	return newHarnessWith(t, compiled(t), cfg, setup{})
}

// newHarnessOf is a harness over a compiled project of the test's own.
func newHarnessOf(t testing.TB, bytes []byte, cfg Config) *harness {
	t.Helper()
	return newHarnessWith(t, bytes, cfg, setup{})
}

// newHarnessWith is newHarnessOf with the gateway set up as set says.
func newHarnessWith(t testing.TB, bytes []byte, cfg Config, set setup) *harness {
	t.Helper()
	h := &harness{
		mn: peertest.Net(t), Workers: &recordingWorkers{},
		CM: cmmock.New(cm.Defaults()), clock: &fakeClock{at: time.Unix(1_700_000_000, 0)},
	}
	h.Reg = manifeststest.Serve(t, h.instance(t))
	workers := h.instance(t)
	workertest.Serve(t, workers, h.Workers)
	found := []protocol.ID{manifests.Protocol, worker.Protocol, cm.Protocol}
	if set.full {
		h.Full = &recordingWorkers{err: invoke.ErrAtCapacity}
		full := h.instance(t)
		workertest.Serve(t, full, h.Full)
		placement := placementtest.Serve(t, h.instance(t))
		placement.Set(service.Worker, placements.Deployment("shop", "prod"), placements.Advice{Candidates: []placements.Candidate{
			{Peer: full.ID(), Holds: true}, {Peer: workers.ID()},
		}})
		h.Placement, h.workers, h.full = placement, workers.ID(), full.ID()
		found = append(found, placements.Protocol)
	}
	certs := h.instance(t)
	certs.Start(t, service.CM, h.CM.On(certs.For(t, service.CM)))
	h.publish(t, bytes, cfg.CloudFqdn)

	h.in = h.instance(t)
	h.in.Configure(gatewayclient.Descriptor.Name, section(cfg, set.issuing))
	for _, id := range found {
		require.Eventually(t, func() bool { return len(discovery.Find(h.in, id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond, "discovery never found %s", id)
	}
	s, err := New(h.in.For(t, gatewayclient.Descriptor.Name))
	require.NoError(t, err)
	s.now = h.clock.Now
	if set.meter != nil {
		s.meter = set.meter
	}
	if set.logger != nil {
		s.logger = set.logger
	}
	h.asks = &asks{cm: h.CM}
	h.tapes = append(h.tapes, h.Workers, h.asks)
	if h.Full != nil {
		h.tapes = append(h.tapes, h.Full)
	}
	for _, kept := range []any{set.meter, set.logger} {
		if tp, ok := kept.(tape); ok {
			h.tapes = append(h.tapes, tp)
		}
	}
	h.in.Start(t, gatewayclient.Descriptor.Name, s)
	h.Gateway = s
	return h
}

// instance is a new instance on the harness's network.
func (h *harness) instance(t testing.TB) *servicetest.Instance {
	t.Helper()
	in := servicetest.New(t, h.mn, h.nodes...)
	h.nodes = append(h.nodes, in)
	return in
}

// hot has placement advise the worker with room as the one holding an instance of the
// resource at handle, as placement advises one it was told so.
func (h *harness) hot(handle string) {
	h.Placement.Set(service.Worker, handle, placements.Advice{Candidates: []placements.Candidate{
		{Peer: h.workers, Holds: true}, {Peer: h.full},
	}})
}

// publish publishes compiled as the next revision of shop/prod, claiming its names
// under cloud.
func (h *harness) publish(t testing.TB, compiled []byte, cloud string, extra ...string) {
	t.Helper()
	var hosts []string
	if p, err := specs.Load(compiled); err == nil {
		hosts = hostsOf(t, p, cloud)
	}
	h.revision++
	h.Reg.Publish(t, manifests.Publication{
		Project: "shop", Environment: "prod", Revision: h.revision, Compiled: compiled, Hosts: append(hosts, extra...),
	})
}

// section is the gateway's section as a node decodes it: the cloud-wide cm block,
// issuing with wildcards when told to, and the gateway's own.
func section(cfg Config, issuing bool) func(any) error {
	return func(into any) error {
		if c, ok := into.(*hostConfig); ok {
			*c = hostConfig{Config: cfg, CloudFqdn: cfg.CloudFqdn}
			return nil
		}
		wide := cloudWide{CloudFqdn: cfg.CloudFqdn}
		if issuing {
			wide.CM.Certificate.ACME = certificate.ACME{Enabled: true}
			wide.CM.Certificate.Wildcard = true
		}
		raw, err := yaml.Marshal(wide)
		if err != nil {
			return err
		}
		return yaml.Unmarshal(raw, into)
	}
}

// cloudWide is what a node decodes into every section before the section's own.
type cloudWide struct {
	CloudFqdn string    `yaml:"cloudfqdn,omitempty"`
	CM        cm.Config `yaml:"cm,omitempty"`
}

// do is the gateway's answer to one request, sent again as again says.
func (h *harness) do(t testing.TB, method, url string, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	return h.answered(t, func() *http.Request {
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		r.RemoteAddr = "203.0.113.7:51000"
		for i := 0; i+1 < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		return r
	})
}

func compiled(t testing.TB) []byte {
	t.Helper()

	comp, err := schema.New(
		schema.WithLocal("../../pkg/tcc/taubyte/v2/fixtures/basic"),
		schema.WithBranch("main"),
		schema.WithProject("shop"))
	require.NoError(t, err)

	obj, _, err := comp.Compile(context.Background())
	require.NoError(t, err)

	c, err := specs.Map(obj)
	require.NoError(t, err)
	return encoded(t, c)
}

// decoded is published bytes as their message, for a test to change one.
func decoded(t testing.TB, b []byte) *pb.Compiled {
	t.Helper()
	c := new(pb.Compiled)
	require.NoError(t, c.UnmarshalVT(b))
	return c
}

// encoded is a compiled object as the bytes manifests holds.
func encoded(t testing.TB, c *pb.Compiled) []byte {
	t.Helper()
	b, err := specs.Encode(c)
	require.NoError(t, err)
	return b
}

// recordingWorkers is the worker on the network: it answers with what it was asked,
// so a test reads back exactly what the route produced, and admits what a test says.
type recordingWorkers struct {
	mu    sync.Mutex
	calls []call
	err   error
	reply *invoke.Response

	// shaped is what each transformer answers, by function name. A name with no
	// entry forwards the request unchanged, which is what a transformer that
	// decided to change nothing does.
	shaped map[string]*invoke.Outcome
	// shapeErr is a transformer that could not be run, by function name.
	shapeErr map[string]error
	// transformed records every transformer that was asked, in order.
	transformed []call

	// routing is what each router answers, by function name; routeErr is a
	// router that could not be run. routed records every router asked.
	routing  map[string]*invoke.Routing
	routeErr map[string]error
	routed   []call

	// admitted is every instance a validator was asked about, with the store's
	// settings; refuse is what it answers.
	admitted []string
	declared []map[string]string
	refuse   error

	// guard is what a route's guard answers, by function name; guardErr is a guard
	// that could not be run. A name with no entry grants subscribe and publish.
	guard    map[string]*invoke.Admission
	guardErr error
	guarded  []call

	// site is the files every package route is answered from, as a worker that
	// unpacked a package's build answers; filesErr is why it cannot answer. filed
	// records every package route asked.
	site     *site.Files
	filesErr error
	filed    []filed

	// listening is where a test's own workload answers every port a route names: a
	// real socket, which the worker's splice carries as it carries a container's.
	listening string
}

// filed is one package route a worker was asked to answer.
type filed struct {
	at      worker.Target
	serving site.Serving
	method  string
	path    string
}

// Files answers a package route from the files the worker holds, as a worker serving
// a package's build does.
func (w *recordingWorkers) Files(_ context.Context, at worker.Target, serving site.Serving, method, path string) (*invoke.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.filed = append(w.filed, filed{at: at, serving: serving, method: method, path: path})
	if w.filesErr != nil {
		return nil, w.filesErr
	}
	if w.site == nil {
		return nil, fmt.Errorf("%w: package %s", worker.ErrNoArtifact, at.Name)
	}
	return w.site.Serve(serving, method, path), nil
}

// hosting is the worker answering every package route from content, a build's
// tarball, until a test says otherwise.
func (w *recordingWorkers) hosting(t testing.TB, content []byte) {
	t.Helper()
	files, err := site.Unpack(bytes.NewReader(content), filepath.Join(t.TempDir(), "files"), site.MaxSize)
	require.NoError(t, err)
	t.Cleanup(func() { files.Close() })
	w.mu.Lock()
	defer w.mu.Unlock()
	w.site, w.filesErr = files, nil
}

// failFiles is every package route answered with err.
func (w *recordingWorkers) failFiles(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.filesErr = err
}

func (w *recordingWorkers) filesAsked() []filed {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]filed(nil), w.filed...)
}

var errNotHere = errors.New("this worker runs no such workload")

func (w *recordingWorkers) asksRouted() []call {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]call(nil), w.routed...)
}

// Transform stands in for the worker that runs the transformer.
func (w *recordingWorkers) Transform(_ context.Context, at worker.Target, req *invoke.Request) (*invoke.Outcome, error) {
	w.mu.Lock()
	w.transformed = append(w.transformed, call{at: at, req: cloneRequest(req)})
	out, err := w.shaped[at.Name], w.shapeErr[at.Name]
	w.mu.Unlock()

	if err != nil {
		return nil, err
	}
	if out != nil {
		return out, nil
	}
	return &invoke.Outcome{Forward: req}, nil
}

// Route stands in for the worker that runs the router. With no entry it sends
// the request to `function/handled`, which is enough for a test that is about
// something else to get past a router-routed name.
func (w *recordingWorkers) Route(_ context.Context, at worker.Target, req *invoke.Request) (*invoke.Routing, error) {
	w.mu.Lock()
	w.routed = append(w.routed, call{at: at, req: cloneRequest(req)})
	out, err := w.routing[at.Name], w.routeErr[at.Name]
	w.mu.Unlock()

	if err != nil {
		return nil, err
	}
	if out != nil {
		return out, nil
	}
	return &invoke.Routing{To: &invoke.Destination{Kind: "function", Name: "handled"}}, nil
}

func (*recordingWorkers) Direct(context.Context, worker.Target, *invoke.Connection, []byte) (*invoke.Direction, error) {
	return nil, errNotHere
}

func (*recordingWorkers) Authorize(context.Context, worker.Target, *invoke.Connection) (*invoke.Verdict, error) {
	return nil, errNotHere
}

func (*recordingWorkers) Lookup(context.Context, worker.Target, invoke.Question) (*invoke.Resolution, error) {
	return nil, errNotHere
}

func (w *recordingWorkers) AdmitInstance(_ context.Context, _ string, settings map[string]string, instance string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.admitted = append(w.admitted, instance)
	w.declared = append(w.declared, settings)
	return w.refuse
}

func (w *recordingWorkers) AdmitRequest(_ context.Context, at worker.Target, req *invoke.Request) (*invoke.Admission, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.guarded = append(w.guarded, call{at: at, req: cloneRequest(req)})
	if w.guardErr != nil {
		return nil, w.guardErr
	}
	if a, ok := w.guard[at.Name]; ok {
		return a, nil
	}
	return &invoke.Admission{Granted: []string{"subscribe", "publish"}}, nil
}

func (w *recordingWorkers) asked() []call {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]call(nil), w.transformed...)
}

func (w *recordingWorkers) seenInstances() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.admitted)
}

func (w *recordingWorkers) settings() []map[string]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.declared)
}

func (w *recordingWorkers) guards() []call {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.guarded)
}

// cloneRequest snapshots what a transformer was handed: the chain mutates the
// request in place, so recording the pointer would record the last transformer's
// output for every entry.
func cloneRequest(req *invoke.Request) *invoke.Request {
	out := *req
	out.Headers = make(map[string][]string, len(req.Headers))
	for k, v := range req.Headers {
		out.Headers[k] = append([]string(nil), v...)
	}
	out.Body = append([]byte(nil), req.Body...)
	return &out
}

type call struct {
	at  specs.Address
	req *invoke.Request

	// port is the named port a request was delivered over, "" for one that
	// was invoked.
	port string
}

func (w *recordingWorkers) Invoke(_ context.Context, at worker.Target, req *invoke.Request) (*invoke.Response, error) {
	return w.served(call{at: at, req: req})
}

// served records one delivery and answers it.
func (w *recordingWorkers) served(c call) (*invoke.Response, error) {
	w.mu.Lock()
	w.calls = append(w.calls, c)
	err, reply := w.err, w.reply
	w.mu.Unlock()

	if err != nil {
		return nil, err
	}
	if reply != nil {
		return reply, nil
	}
	headers := map[string][]string{"X-Served": {c.at.Kind + "/" + c.at.Name}}
	if c.port != "" {
		headers["X-Port"] = []string{c.port}
	}
	return &invoke.Response{Status: http.StatusOK, Headers: headers, Body: []byte(c.req.Path)}, nil
}

// Conn stands in for a connection to a workload's named port: what is spoken
// over it is HTTP, answered the way Invoke answers, and recorded with the
// port it came in on. A test serving its own workload is dialled instead.
func (w *recordingWorkers) Conn(ctx context.Context, at worker.Target, port string) (net.Conn, error) {
	w.mu.Lock()
	err, listening := w.err, w.listening
	if err != nil || listening != "" {
		w.calls = append(w.calls, call{at: at, port: port})
	}
	w.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if listening != "" {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", listening)
	}

	client, workload := net.Pipe()
	go func() {
		defer workload.Close()
		hr, err := http.ReadRequest(bufio.NewReader(workload))
		if err != nil {
			return
		}
		body, err := io.ReadAll(hr.Body)
		if err != nil {
			return
		}
		res, err := w.served(call{at: at, port: port, req: &invoke.Request{
			Method: hr.Method, Path: hr.URL.Path, Headers: hr.Header, Body: body,
		}})
		if err != nil {
			return
		}
		out := &http.Response{
			StatusCode: res.Status, ProtoMajor: 1, ProtoMinor: 1,
			Header: res.Headers, Body: io.NopCloser(bytes.NewReader(res.Body)),
			ContentLength: int64(len(res.Body)),
		}
		out.Write(workload)
	}()
	return client, nil
}

func (w *recordingWorkers) mark() []int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return []int{len(w.calls), len(w.transformed), len(w.routed), len(w.admitted), len(w.guarded), len(w.filed)}
}

func (w *recordingWorkers) rewind(mark []int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls, w.transformed, w.routed = w.calls[:mark[0]], w.transformed[:mark[1]], w.routed[:mark[2]]
	w.admitted, w.declared = w.admitted[:mark[3]], w.declared[:mark[3]]
	w.guarded, w.filed = w.guarded[:mark[4]], w.filed[:mark[5]]
}

func (w *recordingWorkers) seen() []call {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]call(nil), w.calls...)
}

func (w *recordingWorkers) fail(err error) {
	w.mu.Lock()
	w.err = err
	w.mu.Unlock()
}

func (w *recordingWorkers) answer(res *invoke.Response) {
	w.mu.Lock()
	w.reply = res
	w.mu.Unlock()
}

type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

func httptestRequest(method, path, host string) *http.Request {
	r := httptest.NewRequest(method, "http://placeholder"+path, strings.NewReader(""))
	r.Host = host
	r.URL.Host = ""
	r.RemoteAddr = "203.0.113.7:51000"
	return r
}

func recorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }
