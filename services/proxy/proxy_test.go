package proxy

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/libp2p/go-libp2p/core/network"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/invoke"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	cmclient "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
	proxyclient "github.com/taubyte/tau/services/proxy/client"
	worker "github.com/taubyte/tau/services/worker/client"
	"github.com/taubyte/tau/services/worker/workertest"
)

// Every test carries real bytes over real sockets.

// Every id is a real CID: a compiled resource is told apart from an access entry by
// its id passing the identity validator, so a made-up one is silently no resource.
const (
	projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"
	appID     = "c204cc45-2b5d-8f46-ac76-fff127e1794e"
	proxyID   = "93045188-aa64-809f-839d-cfa4d8aa77bb"
	zoneID    = "0ce8bbbb-9922-822e-be03-9459185588f3"
	acmeID    = "5b0e6f43-1c2d-4c4e-9a51-6f0f3c1d2e7a"
	givenID   = "9e7d1a52-3b4c-4d6e-8f70-1a2b3c4d5e6f"
)

// declared is the proxy a test declares, block by block as an author writes it,
// and how the project's zone names it. A block left empty is not written.
type declared struct {
	service    string
	routing    string
	tls        string
	rateLimit  string
	authorizer string
	lifetime   string

	// injected is the labels the project's zone injects onto the proxy.
	injected []string

	// uncompilable is what no compile produces, made of the compiled proxy after it.
	uncompilable []uncompilable
}

func servable() *declared {
	return &declared{service: "postgres", routing: forwarding}
}

const forwarding = "forward:\n    service:\n        name: db\n        port: pg\n"

// injected is d with the project's zone injecting labels onto it.
func injected(d *declared, labels ...string) *declared {
	d.injected = labels
	return d
}

func (d *declared) yaml() string {
	out := "id: " + proxyID + "\n"
	if d.service != "" {
		out += "service: " + d.service + "\n"
	}
	return out + d.routing + d.tls + d.rateLimit + d.authorizer + d.lifetime
}

// uncompilable is a change to a compiled proxy that no declaration makes: a shape
// tcc refuses, which the proxy has to refuse as well.
type uncompilable interface{ apply(*pb.Proxy) }

type withoutForward struct{}

func (withoutForward) apply(p *pb.Proxy) { p.Forward = nil }

type withoutRouter struct{}

func (withoutRouter) apply(p *pb.Proxy) { p.Router = "" }

// defaultOf is a TLS default naming a certificate the project does not hold.
type defaultOf string

func (d defaultOf) apply(p *pb.Proxy) { p.Tls.Default = string(d) }

// compiledBytes is a project with one proxy forwarding to one service, compiled by
// tcc as a build compiles it, as manifests holds it; with no proxy, the project
// without it.
// declaredID is the id compiledBytes gives the declaration at path when it names none.
func declaredID(path string) string { return uuid.NewSHA1(uuid.NameSpaceURL, []byte(path)).String() }

func compiledBytes(t *testing.T, d *declared) []byte {
	t.Helper()

	zone := "id: " + zoneID + "\nfqdn: shop.example.com\n"
	docs := map[string]string{
		"/project.yaml":                             "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n",
		"/package/db-image.yaml":                    "oci: {}\nsource:\n    image: ghcr.io/acme/postgres:16\n",
		"/service/db.yaml":                          "id: " + appID + "\npackage: db-image\nports:\n    pg:\n        number: 5432\nexecution:\n    memory: 64MB\nscale:\n    min: 1\n    max: 1\n",
		"/package/usher-code.yaml":                  "wasm: {}\n",
		"/function/usher.yaml":                      "package: usher-code\nimplements: proxy-router\nexecution:\n    call: route\n    timeout: 5s\n    memory: 8MB\n",
		"/namespace/edge/meta.yaml":                 "name: edge\n",
		"/namespace/edge/package/bouncer-code.yaml": "wasm: {}\n",
		"/namespace/edge/function/bouncer.yaml":     "package: bouncer-code\nimplements: proxy-authorizer\nexecution:\n    call: authorize\n    timeout: 5s\n    memory: 8MB\n",
		"/certificate/ordered.yaml":                 "id: " + acmeID + "\nnames: [db.shop.example.com]\n",
		"/certificate/given.yaml":                   "id: " + givenID + "\nnames: [db.shop.example.com]\nsource: provided\n",
	}
	if d != nil {
		docs["/proxy/pgwire.yaml"] = d.yaml()
		if len(d.injected) > 0 {
			zone += "inject:\n"
			for _, label := range d.injected {
				zone += "    - name: " + label + "\n      to:\n          proxy: pgwire\n"
			}
		}
	}
	docs["/zone/shop.yaml"] = zone

	fs := fsys.NewMem()
	for path, doc := range docs {
		if path != "/project.yaml" && !strings.HasPrefix(doc, "id: ") {
			doc = "id: " + declaredID(path) + "\n" + doc
		}
		require.NoError(t, fs.WriteFile(path, []byte(doc), 0o644))
	}
	comp, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch("main"), schema.WithProject(projectID))
	require.NoError(t, err)
	obj, _, err := comp.Compile(t.Context())
	require.NoError(t, err)
	c, err := specs.Map(obj)
	require.NoError(t, err)
	if d != nil {
		for _, change := range d.uncompilable {
			change.apply(c.Object.Proxy[proxyID])
		}
	}
	b, err := specs.Encode(c)
	require.NoError(t, err)
	return b
}

// workers is the worker a proxy reaches, on an instance of its own: it records what
// it was asked for, under a lock since each connection is carried on its own
// goroutine, and answers on a real socket.
type workers struct {
	mu   sync.Mutex
	at   specs.Address
	port string
	err  error
	said string

	// direct and authorize are the two proxy worlds. A nil one means this worker
	// runs none, which is what a worker with no such function answers.
	direct    func(*invoke.Connection, []byte) (*invoke.Direction, error)
	authorize func(specs.Address, *invoke.Connection) (*invoke.Verdict, error)

	// speaks is the protocol the workload answers in; nil reads everything it is sent
	// and answers it after said.
	speaks workload
}

// workload is what a fake worker's workload does with one connection.
type workload interface{ serve(c net.Conn) }

var errNotHere = errors.New("this worker runs no such workload")

func (*workers) Invoke(context.Context, worker.Target, *invoke.Request) (*invoke.Response, error) {
	return nil, errNotHere
}

func (*workers) Transform(context.Context, worker.Target, *invoke.Request) (*invoke.Outcome, error) {
	return nil, errNotHere
}

func (*workers) Route(context.Context, worker.Target, *invoke.Request) (*invoke.Routing, error) {
	return nil, errNotHere
}

func (*workers) Lookup(context.Context, worker.Target, invoke.Question) (*invoke.Resolution, error) {
	return nil, errNotHere
}

func (w *workers) Direct(_ context.Context, _ worker.Target, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	w.mu.Lock()
	f := w.direct
	w.mu.Unlock()

	if f == nil {
		return nil, errors.New("that worker runs no proxy router")
	}
	return f(conn, peeked)
}

func (w *workers) Authorize(_ context.Context, at worker.Target, conn *invoke.Connection) (*invoke.Verdict, error) {
	w.mu.Lock()
	f := w.authorize
	w.mu.Unlock()

	if f == nil {
		return nil, errors.New("that worker runs no proxy authorizer")
	}
	return f(at, conn)
}

// asked is the last address and port this was asked to reach.
func (w *workers) asked() (specs.Address, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.at, w.port
}

// forget is this asked to reach nothing yet, for a run of a step of its own.
func (w *workers) forget() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.at, w.port = specs.Address{}, ""
}

func (w *workers) Conn(_ context.Context, at worker.Target, port string) (net.Conn, error) {
	w.mu.Lock()
	w.at, w.port = at, port
	err := w.err
	said, speaks := w.said, w.speaks
	w.mu.Unlock()

	if err != nil {
		return nil, err
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go func() {
		defer l.Close()
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		if speaks != nil {
			speaks.serve(c)
			return
		}
		body, _ := io.ReadAll(c)
		c.Write([]byte(said + string(body)))
	}()
	return net.Dial("tcp", l.Addr().String())
}

// warnings collects what the service told the operator, shared across connection
// goroutines.
type warnings struct {
	mu   sync.Mutex
	said []string
}

// add formats what it was given, so tests can assert on the reason.
func (w *warnings) add(format string, args ...any) {
	w.mu.Lock()
	w.said = append(w.said, fmt.Sprintf(format, args...))
	w.mu.Unlock()
}

// first is what the operator was told, for a test asserting on the reason
// rather than only on there having been one.
func (w *warnings) first() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.said) == 0 {
		return ""
	}
	return w.said[0]
}

func (w *warnings) len() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.said)
}

// told says one thing the operator was told mentions about.
func (w *warnings) told(about string) bool {
	return w.toldSince(0, about)
}

// toldSince is told, of what was said after the first n.
func (w *warnings) toldSince(n int, about string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.ContainsFunc(w.said[min(n, len(w.said)):], func(s string) bool { return strings.Contains(s, about) })
}

func (w *warnings) all() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.said, "\n")
}

// forget is the operator told nothing yet, for a run of a step of its own.
func (w *warnings) forget() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.said = nil
}

// cloud is what a proxy reaches, each on an instance of its own and found by
// discovery: manifests holding the project, the worker, cm giving each proxy its SRV
// id, and placement, which places every workload on the worker and says what a proxy
// carries once placing has it. A cloud issuing orders certificates and answers with
// wildcards.
type cloud struct {
	mn        *peer.Mocknet
	nodes     []*servicetest.Instance
	register  *manifeststest.Register
	cm        *cmmock.CM
	placement *placementtest.Placement
	revision  uint64
	issuing   bool
}

// wildcardOf is the certificate cm serves a generated name with in a cloud answering
// with wildcards: its deployment's domain's.
func wildcardOf(name string) string {
	_, domain, _ := strings.Cut(name, ".")
	return "*." + domain
}

// certifying has c issue, cm holding the wildcard it serves name with; the pool is
// the one a client trusts it through.
func (c *cloud) certifying(t *testing.T, name string) *x509.CertPool {
	t.Helper()
	blob, pool := selfSigned(t, wildcardOf(name))
	cert, key := split(t, blob)
	c.issuing = true
	c.cm.Issue(wildcardOf(name), cmmock.Issued{Chain: []byte(cert), Key: []byte(key)})
	return pool
}

// servicesZone is the zone the tests' cloud names its services under.
const servicesZone = "tau.example.io"

// newCloud is a cloud deploying res, its worker w.
func newCloud(t *testing.T, res *declared, w *workers) *cloud {
	t.Helper()
	c := cloudOf(t, w)
	c.deploy(t, res)
	return c
}

// cloudOf is a cloud that has deployed nothing, its worker w.
func cloudOf(t *testing.T, w *workers) *cloud {
	t.Helper()
	mn := peertest.Net(t)
	reg, worker, cm := servicetest.New(t, mn), servicetest.New(t, mn), servicetest.New(t, mn)
	c := &cloud{mn: mn, nodes: []*servicetest.Instance{reg, worker, cm}, register: manifeststest.Serve(t, reg),
		cm: cmmock.New(cmclient.Defaults()).UnderServices(servicesZone)}
	workertest.Serve(t, worker, w)
	cm.Start(t, service.CM, c.cm.On(cm.For(t, service.CM)))
	in := servicetest.New(t, mn, c.nodes...)
	c.placement = placementtest.Serve(t, in)
	c.nodes = append(c.nodes, in)
	c.placement.FailListeners(errNothingSaid)
	c.placement.SetEvery(service.Worker, placements.Advice{Candidates: []placements.Candidate{{Peer: worker.ID()}}})
	return c
}

// errNothingSaid is placement saying nothing of what a proxy carries, until placing.
var errNothingSaid = errors.New("placement says nothing of what a proxy carries")

// cloudZone is the zone the tests' cloud generates names in, and placed is where
// the project's deployment sits in it.
const cloudZone = "tau.example.io"

var placed = specs.Place{Deployment: "k3x9q2mf", Cloud: cloudZone}

// hostsOf is every name compiled answers on, a generated one completed in placed,
// as a deploy publishes them.
func hostsOf(t *testing.T, compiled []byte) []string {
	t.Helper()
	p, err := specs.Load(compiled)
	require.NoError(t, err)
	var out []string
	for _, h := range p.Hosts() {
		if !h.Generated {
			out = append(out, h.Fqdn)
		} else if name := h.In(placed); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// generatedName is the name the cloud generates for res's proxy.
func generatedName(t *testing.T, res *declared) string {
	t.Helper()
	p, err := specs.Load(compiledBytes(t, res))
	require.NoError(t, err)
	for _, h := range p.Hosts() {
		if h.Generated && h.Kind == specs.KindProxy && h.Name == "pgwire" {
			return h.In(placed)
		}
	}
	t.Fatal("pgwire has no generated name")
	return ""
}

// deploy publishes res as the project's next revision, with the names and the SRV
// ids a deploy gives it.
func (c *cloud) deploy(t *testing.T, res *declared) {
	t.Helper()
	p, err := specs.Load(compiledBytes(t, res.compilable()))
	require.NoError(t, err)
	for _, id := range p.IDs(specs.KindProxy) {
		c.cm.AssignSrv(projectID, "prod", "", id)
	}
	c.publish(t, res)
}

// publish publishes res as the project's next revision, with the names a deploy
// gives it and no SRV id.
func (c *cloud) publish(t *testing.T, res *declared) {
	t.Helper()
	c.revision++
	// The names are the declaration's: a change no compile makes leaves an object Load
	// refuses, so they cannot be read back from it.
	c.register.Publish(t, manifests.Publication{Project: projectID, Environment: "prod", Revision: c.revision,
		Compiled: compiledBytes(t, res), Hosts: hostsOf(t, compiledBytes(t, res.compilable()))})
}

// compilable is d as a compile produces it, without the changes no compile makes.
func (d *declared) compilable() *declared {
	if d == nil {
		return nil
	}
	c := *d
	c.uncompilable = nil
	return &c
}

// placing has placement say what each proxy carries: what carry says. Until then a
// proxy serves what it was handed, and its sweeps leave it served.
func (c *cloud) placing(t *testing.T) {
	t.Helper()
	c.placement.FailListeners(nil)
}

// carry is what placement has s carry from now on.
func (c *cloud) carry(s *proxied, binds ...Bind) {
	ls := make([]placements.Listener, 0, len(binds))
	for _, b := range binds {
		ls = append(ls, placements.Listener{Project: b.Project, Environment: b.Environment, Scope: b.Scope, Name: b.Name})
	}
	c.placement.SetListeners(s.h.Peer().ID(), ls...)
}

// proxied is a proxy in its cloud: what a test reaches through it, and the network that
// carries what it reaches.
type proxied struct {
	*Service
	cloud *cloud
	node  *servicetest.Instance
	// reaches is each service the proxy reaches, and the nodes of its cloud serving it.
	reaches map[protocol.ID][]libp2ppeer.ID
}

// rejoined waits until the proxy is connected to every node serving what it reaches
// and its discovery finds each of them again. A cut lasts longer than a run, and
// discovery doubts a node for a while after its connection is lost: a run begun
// before then is faulted, or finds nothing, however many times it is run.
func (p *proxied) rejoined(t testing.TB) {
	t.Helper()
	require.Eventually(t, func() bool {
		for id, at := range p.reaches {
			known := discovery.Find(p.node, id).Known()
			for _, n := range at {
				if p.node.Host().Network().Connectedness(n) != network.Connected || !slices.Contains(known, n) {
					return false
				}
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "the proxy never found its cloud's services again")
}

// faults is how many faults the network has made so far on the streams between the
// proxy's node and every other node of its cloud. It only grows.
func (p *proxied) faults() uint64 {
	var n uint64
	for _, in := range p.cloud.nodes {
		n += p.cloud.mn.Faulted(p.h.Peer().ID(), in.ID())
	}
	return n
}

// attempts bounds the runs of a step before one is carried intact: at the profiles'
// rates, that many faulted in a row, each begun once the proxy rejoined its cloud, is
// a fault the step itself makes.
const attempts = 20

// intact runs step until a run of it is carried with no fault on the proxy's streams,
// and answers that run. Each faulted run is checked by faulted, with what the contract
// promises whatever the network did.
func intact[T any](t *testing.T, p *proxied, step func() T, faulted func(T)) T {
	t.Helper()
	for range attempts {
		p.rejoined(t)
		before := p.faults()
		got := step()
		if p.faults() == before {
			return got
		}
		faulted(got)
	}
	t.Fatalf("no run in %d was carried with no fault on the proxy's streams", attempts)
	var zero T
	return zero
}

// trial is one run of a step, and the faults the network had made when it began.
type trial struct {
	n      int
	p      *proxied
	before uint64
}

// faulted is whether the network has made a fault on the proxy's streams since this
// run began.
func (r trial) faulted() bool { return r.p.faults() != r.before }

// until waits for cond, or for the run to be faulted, and says whether cond came true.
func (r trial) until(t *testing.T, cond func() bool, wait time.Duration, msg string) bool {
	t.Helper()
	var came bool
	require.Eventually(t, func() bool {
		if cond() {
			came = true
			return true
		}
		return r.faulted()
	}, wait, 20*time.Millisecond, msg)
	return came
}

// trials runs step until a run of it finishes with no fault on the proxy's streams.
// A step asserts exactly only what it saw before its run faulted, and gives the run
// up at the first wait the network ended.
func (p *proxied) trials(t *testing.T, step func(r trial)) {
	t.Helper()
	for n := range attempts {
		p.rejoined(t)
		r := trial{n: n, p: p, before: p.faults()}
		step(r)
		if !r.faulted() {
			return
		}
	}
	t.Fatalf("no run in %d was carried with no fault on the proxy's streams", attempts)
}

// prefixOf is the check of a faulted exchange whose intact answer is want: a
// connection the network failed ends early, with what it carried before.
func prefixOf(t *testing.T, want string) func(string) {
	return func(got string) {
		t.Helper()
		require.True(t, strings.HasPrefix(want, got), "a faulted exchange answered %q, which no exchange answering %q begins with", got, want)
	}
}

// says is body said through p until an exchange is carried intact, and what came back.
// Each run first forgets what fresh says.
func (p *proxied) says(t *testing.T, sock Socket, body, want string, fresh ...forgets) string {
	t.Helper()
	return intact(t, p, func() string {
		forget(fresh)
		return says(t, sock, body)
	}, prefixOf(t, want))
}

// tb is what a step's helpers fail through: a test, or one run of a step.
type tb interface {
	require.TestingT
	Helper()
	Cleanup(func())
	Context() context.Context
}

// run is one run of a conversation through a proxy. What failed in it is kept from the
// test until the run is known to have been carried intact or not.
type run struct {
	t        *testing.T
	failures []string
	ended    error
	cleanups []func()
}

func (r *run) Helper()                  {}
func (r *run) Context() context.Context { return r.t.Context() }
func (r *run) Cleanup(f func())         { r.cleanups = append(r.cleanups, f) }
func (r *run) FailNow()                 { runtime.Goexit() }
func (r *run) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *run) clean() {
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		r.cleanups[i]()
	}
}

// hungUp is a conversation's connection ending with err: the end of the run, which a
// run the network faulted may come to, as a connection over a network that failed
// does. In a test it is a failure.
func hungUp(t tb, err error) {
	t.Helper()
	if r, ok := t.(*run); ok {
		r.ended = err
		runtime.Goexit()
	}
	require.NoError(t, err)
}

// alive is err as a conversation checks it: nil, or the connection ending.
func alive(t tb, err error) {
	t.Helper()
	if err != nil {
		hungUp(t, err)
	}
}

// converse runs talk through p until a run of it is carried with no fault on the
// proxy's streams. A run the network faulted may end early and nothing else: whatever
// it read before was what the conversation says. A run it did not fault must pass.
func (p *proxied) converse(t *testing.T, talk func(t tb), fresh ...forgets) {
	t.Helper()
	for range attempts {
		p.rejoined(t)
		forget(fresh)
		r := &run{t: t}
		before := p.faults()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer r.clean()
			talk(r)
		}()
		<-done
		faulted := p.faults() != before
		if len(r.failures) > 0 {
			t.Fatalf("a conversation through the proxy went wrong (the network faulted it: %t):\n%s", faulted, strings.Join(r.failures, "\n"))
		}
		if !faulted {
			require.NoError(t, r.ended, "the connection ended with no fault on the proxy's streams")
			return
		}
	}
	t.Fatalf("no conversation in %d was carried with no fault on the proxy's streams", attempts)
}

// serving is b served on s, sent again while it answers what the contract says to
// send again, once s has rejoined its cloud.
func serving(t *testing.T, s *proxied, b Bind) (Socket, error) {
	t.Helper()
	s.rejoined(t)
	return rpctest.Again(t, func() (Socket, error) { return s.Serve(t.Context(), b) })
}

// socketOf is b served on s.
func socketOf(t *testing.T, s *proxied, b Bind) Socket {
	t.Helper()
	sock, err := serving(t, s, b)
	require.NoError(t, err)
	return sock
}

// proxy is a proxy started on an instance of its own in the cloud, its section cfg,
// whose clients wait for a service they cannot reach yet as a node's own do. It
// sweeps every 20ms unless cfg says otherwise.
func (c *cloud) proxy(t *testing.T, cfg Config) (*proxied, *warnings) {
	t.Helper()
	in := servicetest.New(t, c.mn, c.nodes...)
	servicetest.Reaching(in.Node)
	if cfg.Sweep == 0 {
		cfg.Sweep = 20 * time.Millisecond
	}
	in.Configure(proxyclient.Name, func(into any) error {
		section := hostConfig{Config: cfg, CloudFqdn: cfg.CloudFqdn}
		if c.issuing {
			section.CM.Certificate = cmclient.CertificateConfig{ACME: certificate.ACME{Enabled: true}, Wildcard: true}
		}
		*into.(*hostConfig) = section
		return nil
	})
	reaches := map[protocol.ID][]libp2ppeer.ID{}
	for _, id := range []protocol.ID{manifests.Protocol, worker.Protocol, cmclient.Protocol, placements.Protocol} {
		for _, n := range c.nodes {
			if slices.Contains(n.Host().Mux().Protocols(), id) {
				reaches[id] = append(reaches[id], n.ID())
			}
		}
	}
	s, err := New(in.For(t, proxyclient.Name))
	require.NoError(t, err)
	said := &warnings{}
	s.warn = said.add
	p := &proxied{Service: s, cloud: c, node: in, reaches: reaches}
	p.rejoined(t)
	in.Start(t, proxyclient.Name, s)
	return p, said
}

// served is a proxy in a cloud deploying res, with no placement to say what it
// carries.
func served(t *testing.T, cfg Config, res *declared, w *workers) (*proxied, *warnings) {
	t.Helper()
	return newCloud(t, res, w).proxy(t, cfg)
}

func pgwire() Bind {
	return Bind{Project: projectID, Environment: "prod", Name: "pgwire"}
}

// serve is a proxy accepting on a listener of the test's own.
func serve(t *testing.T, res *declared, w *workers) (*proxied, net.Listener, *warnings) {
	t.Helper()
	s, said := served(t, Config{}, res, w)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, s.Accept(t.Context(), l, pgwire()))
	return s, l, said
}

// exchanged is body said through p on l until an exchange is carried intact, and what
// came back, read to its end. Each run first forgets what fresh says.
func (p *proxied) exchanged(t *testing.T, l net.Listener, body, want string, fresh ...forgets) string {
	t.Helper()
	return p.exchangedAt(t, l.Addr().String(), body, want, fresh...)
}

func (p *proxied) exchangedAt(t *testing.T, addr, body, want string, fresh ...forgets) string {
	t.Helper()
	r := intact(t, p, func() reply {
		forget(fresh)
		return saysTo(t, addr, body)
	}, func(r reply) { prefixOf(t, want)(r.body) })
	require.NoError(t, r.err)
	return r.body
}

// forgets is a fake that records what it was asked, made to forget it for a run of its
// own.
type forgets interface{ forget() }

func forget(fresh []forgets) {
	for _, f := range fresh {
		f.forget()
	}
}

func TestAConnectionIsCarriedToTheWorkload(t *testing.T) {
	w := &workers{said: "pong:"}
	s, l, _ := serve(t, servable(), w)

	require.Equal(t, "pong:ping", s.exchanged(t, l, "ping", "pong:ping"), "the bytes went both ways")

	at, port := w.asked()
	require.Equal(t, "service", at.Kind)
	require.Equal(t, "db", at.Name)
	require.Equal(t, "pg", port, "the workload's own port, by the name the author declared")
}

// A FULL WORKER CARRIES NOTHING, so the connection goes on to the next worker
// placement advises: a refusal for room ran nothing.
func TestAFullWorkerHandsTheConnectionOn(t *testing.T) {
	w := &workers{said: "pong:"}
	c := newCloud(t, servable(), w)
	c.placing(t)
	busy := &workers{err: invoke.ErrAtCapacity}
	full := servicetest.New(t, c.mn, c.nodes...)
	workertest.Serve(t, full, busy)
	c.nodes = append(c.nodes, full)
	c.placement.Set(service.Worker, placements.Deployment(projectID, "prod"), placements.Advice{Candidates: []placements.Candidate{
		{Peer: full.ID(), Holds: true}, {Peer: c.nodes[1].ID()},
	}})

	s, _ := c.proxy(t, Config{})
	addr := carriedAt(t, c, s)

	require.Equal(t, "pong:ping", s.exchangedAt(t, addr, "ping", "pong:ping", busy), "the worker with room carried it")

	at, _ := busy.asked()
	require.Equal(t, "db", at.Name, "the full worker was asked first")
}

// accepting is a listener of the test's own s carries pgwire on. Only a proxy with
// no placement to ask keeps it: a sweep closes every listener placement does not
// name.
func accepting(t *testing.T, s *proxied) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, s.Accept(t.Context(), l, pgwire()))
	return l
}

// carriedSocket is the socket s serves pgwire on once placement has it carry pgwire.
func carriedSocket(t *testing.T, c *cloud, s *proxied) Socket {
	t.Helper()
	c.carry(s, pgwire())
	var sock Socket
	require.Eventually(t, func() bool {
		got := s.Serving()
		if len(got) != 1 {
			return false
		}
		sock = got[0]
		return true
	}, 10*time.Second, 5*time.Millisecond, "the proxy never served what placement has it carry")
	return sock
}

// carriedAt is the address s serves pgwire on once placement has it carry pgwire.
func carriedAt(t *testing.T, c *cloud, s *proxied) string {
	t.Helper()
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(int(carriedSocket(t, c, s).Port)))
}

// A WORKER HOLDING AN INSTANCE OF WHAT A PROXY FORWARDS TO CARRIES THE CONNECTION,
// ahead of the deployment's top worker: the proxy names the workload to placement
// by its handle.
func TestAWorkerWithAnInstanceOfTheWorkloadCarriesTheConnection(t *testing.T) {
	w := &workers{said: "pong:"}
	c := newCloud(t, servable(), w)
	c.placing(t)
	busy := &workers{err: invoke.ErrAtCapacity}
	full := servicetest.New(t, c.mn, c.nodes...)
	workertest.Serve(t, full, busy)
	c.nodes = append(c.nodes, full)
	c.placement.Set(service.Worker, placements.Deployment(projectID, "prod"), placements.Advice{Candidates: []placements.Candidate{
		{Peer: full.ID(), Holds: true}, {Peer: c.nodes[1].ID()},
	}})
	db := specs.Handle(projectID, "prod", appID)
	c.placement.Set(service.Worker, db, placements.Advice{Candidates: []placements.Candidate{
		{Peer: c.nodes[1].ID(), Holds: true}, {Peer: full.ID()},
	}})

	s, _ := c.proxy(t, Config{})
	addr := carriedAt(t, c, s)

	require.Equal(t, "pong:ping", s.exchangedAt(t, addr, "ping", "pong:ping", busy))

	at, _ := busy.asked()
	require.Empty(t, at.Name, "the deployment's top worker was asked, though it holds no instance")
	require.Contains(t, c.placement.Asked(), db)
}

// crowded is a worker with no room for anything a proxy asks of it, counting each
// ask.
type crowded struct{ asks atomic.Int32 }

func (c *crowded) forget() { c.asks.Store(0) }

func (c *crowded) authorize(specs.Address, *invoke.Connection) (*invoke.Verdict, error) {
	c.asks.Add(1)
	return nil, invoke.ErrAtCapacity
}

func (c *crowded) direct(*invoke.Connection, []byte) (*invoke.Direction, error) {
	c.asks.Add(1)
	return nil, invoke.ErrAtCapacity
}

// EVERY FUNCTION A PROXY ASKS IS PLACED BY ITS HANDLE: its authorizer and its router,
// as the workload it carries to is. With the worker with room holding an instance of
// each, the full worker the deployment's advice puts first is asked nothing.
func TestTheAuthorizerAndTheRouterArePlacedByTheirHandles(t *testing.T) {
	allowed := &bouncing{answer: func(*invoke.Connection) (*invoke.Verdict, error) { return &invoke.Verdict{}, nil }}
	steered := &steering{answer: func([]byte) *invoke.Direction {
		return &invoke.Direction{To: &invoke.Endpoint{Kind: "service", Name: "db", Port: "pg"}}
	}}
	res := guardedProxy()
	routed(res)
	c := newCloud(t, res, &workers{said: "pong:", authorize: allowed.authorize, direct: steered.direct})
	c.placing(t)
	crowd := &crowded{}
	busy := &workers{err: invoke.ErrAtCapacity, authorize: crowd.authorize, direct: crowd.direct}
	full := servicetest.New(t, c.mn, c.nodes...)
	workertest.Serve(t, full, busy)
	c.nodes = append(c.nodes, full)
	c.placement.Set(service.Worker, placements.Deployment(projectID, "prod"), placements.Advice{Candidates: []placements.Candidate{
		{Peer: full.ID(), Holds: true}, {Peer: c.nodes[1].ID()},
	}})
	handles := []string{
		specs.Handle(projectID, "prod", declaredID("/namespace/edge/function/bouncer.yaml")),
		specs.Handle(projectID, "prod", declaredID("/function/usher.yaml")),
		specs.Handle(projectID, "prod", appID),
	}
	for _, handle := range handles {
		c.placement.Set(service.Worker, handle, placements.Advice{Candidates: []placements.Candidate{
			{Peer: c.nodes[1].ID(), Holds: true}, {Peer: full.ID()},
		}})
	}

	s, _ := c.proxy(t, Config{CloudFqdn: "tau.example.io"})
	sock := carriedSocket(t, c, s)
	require.Equal(t, "pong:ping", s.says(t, sock, "ping", "pong:ping", crowd, busy, steered))

	require.Zero(t, crowd.asks.Load(), "the deployment's top worker was asked, though it holds no instance")
	at, _ := busy.asked()
	require.Empty(t, at.Name)
	require.Len(t, steered.peeks(), 1)
	asked := c.placement.Asked()
	for _, handle := range handles {
		require.Contains(t, asked, handle)
	}
}

func TestAnOmittedForwardNamespaceResolvesFromTheProxy(t *testing.T) {
	w := &workers{}
	s, l, _ := serve(t, servable(), w)

	s.exchanged(t, l, "", "", w)

	at, _ := w.asked()
	require.Equal(t, "db", at.Name)
	require.Empty(t, at.Scope, "the proxy is at the root, so its forward resolves there")
}

func refusedBy(t *testing.T, change uncompilable) {
	t.Helper()

	res := servable()
	res.uncompilable = append(res.uncompilable, change)

	w := &workers{}
	_, l, said := serve(t, res, w)

	c, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, _ := io.ReadAll(c)
	require.Empty(t, got, "a refused connection is closed with nothing written")
	c.Close()

	require.Eventually(t, func() bool { return said.len() > 0 }, 2*time.Second, 10*time.Millisecond,
		"the operator is told why, because the client cannot be")
	at, _ := w.asked()
	require.Empty(t, at.Name, "and no workload was reached")
}

func TestAnUnreachableWorkloadClosesTheConnection(t *testing.T) {
	w := &workers{err: context.DeadlineExceeded}
	_, l, said := serve(t, servable(), w)

	c, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, _ := io.ReadAll(c)
	c.Close()

	require.Empty(t, got)
	require.Eventually(t, func() bool { return said.len() > 0 }, 2*time.Second, 10*time.Millisecond,
		"and the operator is told")
}

func TestCloseStopsAcceptingNewConnections(t *testing.T) {
	s, _ := served(t, Config{}, servable(), &workers{})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, s.Accept(t.Context(), l, pgwire()))

	addr := l.Addr().String()
	require.NoError(t, s.Close())

	_, err = net.Dial("tcp", addr)
	require.Error(t, err, "the socket is gone")
}

func TestServeBindsEveryAddressOnAnAllocatedPort(t *testing.T) {
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, servable(), &workers{said: "pong:"})

	sock := socketOf(t, s, pgwire())

	require.NotZero(t, sock.Port, "the kernel allocated one")
	require.Equal(t, "postgres", sock.Protocol)
	require.Equal(t, "tcp", sock.Transport)
	require.Equal(t, generatedName(t, servable()), sock.Host, "the proxy's generated name, completed by the cloud's own zone")
	require.Equal(t, cmmock.SrvOf(projectID, "prod", "", proxyID), sock.ID, "the SRV id cm gave it")

	require.Equal(t, []Socket{sock}, s.Serving(), "and that is what this node reports")
}

// A proxy is found by its SRV id, whatever name it answers on: one with none is
// still reported.
func TestAProxyWithNoNameIsFoundByItsSrvID(t *testing.T) {
	s, said := served(t, Config{}, servable(), &workers{})

	sock := socketOf(t, s, pgwire())
	require.NotZero(t, sock.Port)
	require.Empty(t, sock.Host, "a generated name with no cloud zone cannot be spelled")
	require.Equal(t, cmmock.SrvOf(projectID, "prod", "", proxyID), sock.ID)
	require.Equal(t, []Socket{sock}, s.Serving())
	require.Zero(t, said.len())
}

// A proxy cm gave no SRV id, or one whose id cm cannot say, holds no port: nothing
// could find it.
func TestAProxyWithNoSrvIDIsNotServed(t *testing.T) {
	c := cloudOf(t, &workers{})
	c.publish(t, servable())
	s, _ := c.proxy(t, Config{CloudFqdn: "tau.example.io"})
	_, err := serving(t, s, pgwire())
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	require.Empty(t, s.Serving())

	// One ask while cm is out, whose Unavailable is the answer checked: only an ask the
	// network faulted is made again.
	c.cm.AssignSrv(projectID, "prod", "", proxyID)
	c.cm.Fail(errors.New("cm is out"))
	err = intact(t, s, func() error {
		_, err := s.Serve(t.Context(), pgwire())
		return err
	}, func(err error) { require.Error(t, err) })
	require.ErrorContains(t, err, "SRV id")
	require.Empty(t, s.Serving())

	c.cm.Fail(nil)
	sock := socketOf(t, s, pgwire())
	require.Equal(t, cmmock.SrvOf(projectID, "prod", "", proxyID), sock.ID)
}

func TestAProxyAnswersOnV4AndV6(t *testing.T) {
	for _, dial := range []string{"127.0.0.1", "::1"} {
		t.Run(dial, func(t *testing.T) {
			w := &workers{said: "pong:"}
			s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, servable(), w)

			sock := socketOf(t, s, pgwire())

			addr := net.JoinHostPort(dial, strconv.Itoa(int(sock.Port)))
			l, err := net.Listen("tcp", net.JoinHostPort(dial, "0"))
			if err != nil {
				t.Skipf("no %s on this machine: %s", dial, err)
			}
			l.Close()

			require.Equal(t, "pong:ping", s.exchangedAt(t, addr, "ping", "pong:ping"))
		})
	}
}

func TestANameAZoneInjectsIsCompleteOnItsOwn(t *testing.T) {
	s, _ := served(t, Config{}, injected(servable(), "db"), &workers{})

	sock := socketOf(t, s, pgwire())
	require.Equal(t, "db.shop.example.com", sock.Host)
	require.Equal(t, []string{"db.shop.example.com"}, sock.Names)
	require.Equal(t, "postgres", sock.Protocol, "the proxy's own service")
}

// Every name a proxy answers on is its socket's, so each resolves to its holders: the
// names its zone points at it, then its generated one.
func TestEveryNameAProxyAnswersOnIsItsSockets(t *testing.T) {
	res := injected(servable(), "db", "pg")
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, res, &workers{})

	sock := socketOf(t, s, pgwire())
	require.Equal(t, "db.shop.example.com", sock.Host)
	require.Equal(t, []string{"db.shop.example.com", "pg.shop.example.com", generatedName(t, res)}, sock.Names)
}

// unservable is a proxy no cloud serves as declared, refused at bind: STARTTLS on a
// service whose opening a proxy does not speak, which only a compile that skipped
// its check hands over.
func unservable() *declared {
	return &declared{service: "smtp", routing: forwarding, tls: startTLS, uncompilable: []uncompilable{serviceOf("http")}}
}

func TestServeRefusesBeforeItBinds(t *testing.T) {
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, unservable(), &workers{})

	_, err := serving(t, s, pgwire())
	require.ErrorIs(t, err, ErrUnservable)
	require.Empty(t, s.Serving(), "and nothing is published")
}

func TestTheSrvLabelsFallBackToTheVocabularysDefaults(t *testing.T) {
	res := servable()
	res.service = ""
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, res, &workers{})

	sock := socketOf(t, s, pgwire())
	require.Equal(t, "pgwire", sock.Protocol, "the resource's own name, not the name it was looked up by")
	require.Equal(t, Transport, sock.Transport, "which the kind states, because no resource does")
}

func TestServeFailsWhenTheProjectCannotBeRead(t *testing.T) {
	s, _ := served(t, Config{}, servable(), &workers{})

	_, err := serving(t, s, Bind{Project: projectID, Environment: "prod", Name: "nosuch"})
	require.True(t, gone(err), "%v", err)
	require.Empty(t, s.Serving())
}

func TestServeFailsForADeploymentNothingPublished(t *testing.T) {
	s, _ := served(t, Config{}, servable(), &workers{})

	_, err := serving(t, s, Bind{Project: projectID, Environment: "staging", Name: "pgwire"})
	require.True(t, gone(err), "%v", err)
	require.Empty(t, s.Serving())
}

func TestAProxyThatForwardsToNothingClosesTheConnection(t *testing.T) {
	refusedBy(t, withoutForward{})
}

func TestServeAfterCloseBindsNothing(t *testing.T) {
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, servable(), &workers{})
	require.NoError(t, s.Close())

	sock, err := s.Serve(t.Context(), pgwire())
	require.Error(t, err)

	_, dialErr := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(sock.Port))), time.Second)
	require.Error(t, dialErr, "the socket it opened was closed with it")
	require.Empty(t, s.Serving())
}
