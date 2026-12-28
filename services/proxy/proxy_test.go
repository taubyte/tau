package proxy

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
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
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.ContainsFunc(w.said, func(s string) bool { return strings.Contains(s, about) })
}

func (w *warnings) all() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.said, "\n")
}

// cloud is what a proxy reaches, each on an instance of its own and found by
// discovery: manifests holding the project, the worker, cm giving each proxy its SRV
// id, and placement once placing has added it. A cloud issuing orders certificates
// and answers with wildcards.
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
	return c
}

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

// placing adds placement, which has each proxy carry what carry says.
func (c *cloud) placing(t *testing.T) {
	t.Helper()
	in := servicetest.New(t, c.mn, c.nodes...)
	c.placement = placementtest.Serve(t, in)
	c.nodes = append(c.nodes, in)
}

// carry is what placement has s carry from now on.
func (c *cloud) carry(s *Service, binds ...Bind) {
	ls := make([]placements.Listener, 0, len(binds))
	for _, b := range binds {
		ls = append(ls, placements.Listener{Project: b.Project, Environment: b.Environment, Scope: b.Scope, Name: b.Name})
	}
	c.placement.SetListeners(s.h.Peer().ID(), ls...)
}

// carrying is the socket s serves pgwire on once placement has it carry pgwire. A
// proxy in a cloud with placement serves only what placement has it carry, so a test
// that wants placement's advice on workers has it say so.
func (c *cloud) carrying(t *testing.T, s *Service) Socket {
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
	}, 10*time.Second, 5*time.Millisecond, "placement's word did not start it")
	return sock
}

// proxy is a proxy started on an instance of its own in the cloud, its section cfg.
// It sweeps every 20ms unless cfg says otherwise.
func (c *cloud) proxy(t *testing.T, cfg Config) (*Service, *warnings) {
	t.Helper()
	in := servicetest.New(t, c.mn, c.nodes...)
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
	found := []protocol.ID{manifests.Protocol, worker.Protocol, cmclient.Protocol}
	if c.placement != nil {
		found = append(found, placements.Protocol)
	}
	for _, id := range found {
		require.Eventually(t, func() bool { return len(discovery.Find(in, id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond, "discovery never found %s", id)
	}
	s, err := New(in.For(t, proxyclient.Name))
	require.NoError(t, err)
	said := &warnings{}
	s.warn = said.add
	in.Start(t, proxyclient.Name, s)
	return s, said
}

// served is a proxy in a cloud deploying res, with no placement to say what it
// carries.
func served(t *testing.T, cfg Config, res *declared, w *workers) (*Service, *warnings) {
	t.Helper()
	return newCloud(t, res, w).proxy(t, cfg)
}

func pgwire() Bind {
	return Bind{Project: projectID, Environment: "prod", Name: "pgwire"}
}

// serve is a proxy accepting on a listener of the test's own.
func serve(t *testing.T, res *declared, w *workers) (net.Listener, *warnings) {
	t.Helper()
	s, said := served(t, Config{}, res, w)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, s.Accept(t.Context(), l, pgwire()))
	return l, said
}

func TestAConnectionIsCarriedToTheWorkload(t *testing.T) {
	w := &workers{said: "pong:"}
	l, _ := serve(t, servable(), w)

	c, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	defer c.Close()

	_, err = c.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, c.(*net.TCPConn).CloseWrite())

	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, err := io.ReadAll(c)
	require.NoError(t, err)
	require.Equal(t, "pong:ping", string(got), "the bytes went both ways")

	require.Equal(t, "service", w.at.Kind)
	require.Equal(t, "db", w.at.Name)
	require.Equal(t, "pg", w.port, "the workload's own port, by the name the author declared")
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

	s, _ := c.proxy(t, Config{CloudFqdn: "tau.example.io"})
	sock := c.carrying(t, s)

	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(sock.Port))))
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Equal(t, "pong:ping", string(got), "the worker with room carried it")

	at, _ := busy.asked()
	require.Equal(t, "db", at.Name, "the full worker was asked first")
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

	s, _ := c.proxy(t, Config{CloudFqdn: "tau.example.io"})
	sock := c.carrying(t, s)

	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(sock.Port))))
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Equal(t, "pong:ping", string(got))

	at, _ := busy.asked()
	require.Empty(t, at.Name, "the deployment's top worker was asked, though it holds no instance")
	require.Contains(t, c.placement.Asked(), db)
}

// crowded is a worker with no room for anything a proxy asks of it, counting each
// ask.
type crowded struct{ asks atomic.Int32 }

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
	require.Equal(t, "pong:ping", says(t, c.carrying(t, s), "ping"))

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
	l, _ := serve(t, servable(), w)

	c, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	c.(*net.TCPConn).CloseWrite()
	io.ReadAll(c)
	c.Close()

	at, _ := w.asked()
	require.Empty(t, at.Scope, "the proxy is at the root, so its forward resolves there")
}

func refusedBy(t *testing.T, change uncompilable) {
	t.Helper()

	res := servable()
	res.uncompilable = append(res.uncompilable, change)

	w := &workers{}
	l, said := serve(t, res, w)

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
	l, said := serve(t, servable(), w)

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

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)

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

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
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
	_, err := s.Serve(t.Context(), pgwire())
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)
	require.Empty(t, s.Serving())

	c.cm.AssignSrv(projectID, "prod", "", proxyID)
	c.cm.Fail(errors.New("cm is out"))
	_, err = s.Serve(t.Context(), pgwire())
	require.ErrorContains(t, err, "SRV id")
	require.Empty(t, s.Serving())

	c.cm.Fail(nil)
	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	require.Equal(t, cmmock.SrvOf(projectID, "prod", "", proxyID), sock.ID)
}

func TestAProxyAnswersOnV4AndV6(t *testing.T) {
	for _, dial := range []string{"127.0.0.1", "::1"} {
		t.Run(dial, func(t *testing.T) {
			w := &workers{said: "pong:"}
			s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, servable(), w)

			sock, err := s.Serve(t.Context(), pgwire())
			require.NoError(t, err)

			c, err := net.Dial("tcp", net.JoinHostPort(dial, strconv.Itoa(int(sock.Port))))
			if err != nil {
				t.Skipf("no %s on this machine: %s", dial, err)
			}
			defer c.Close()

			_, err = c.Write([]byte("ping"))
			require.NoError(t, err)
			require.NoError(t, c.(*net.TCPConn).CloseWrite())

			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			got, err := io.ReadAll(c)
			require.NoError(t, err)
			require.Equal(t, "pong:ping", string(got))
		})
	}
}

func TestANameAZoneInjectsIsCompleteOnItsOwn(t *testing.T) {
	s, _ := served(t, Config{}, injected(servable(), "db"), &workers{})

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	require.Equal(t, "db.shop.example.com", sock.Host)
	require.Equal(t, []string{"db.shop.example.com"}, sock.Names)
	require.Equal(t, "postgres", sock.Protocol, "the proxy's own service")
}

// Every name a proxy answers on is its socket's, so each resolves to its holders: the
// names its zone points at it, then its generated one.
func TestEveryNameAProxyAnswersOnIsItsSockets(t *testing.T) {
	res := injected(servable(), "db", "pg")
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, res, &workers{})

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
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

	_, err := s.Serve(t.Context(), pgwire())
	require.ErrorIs(t, err, ErrUnservable)
	require.Empty(t, s.Serving(), "and nothing is published")
}

func TestTheSrvLabelsFallBackToTheVocabularysDefaults(t *testing.T) {
	res := servable()
	res.service = ""
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, res, &workers{})

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	require.Equal(t, "pgwire", sock.Protocol, "the resource's own name, not the name it was looked up by")
	require.Equal(t, Transport, sock.Transport, "which the kind states, because no resource does")
}

func TestServeFailsWhenTheProjectCannotBeRead(t *testing.T) {
	s, _ := served(t, Config{}, servable(), &workers{})

	_, err := s.Serve(t.Context(), Bind{Project: projectID, Environment: "prod", Name: "nosuch"})
	require.Error(t, err)
	require.Empty(t, s.Serving())
}

func TestServeFailsForADeploymentNothingPublished(t *testing.T) {
	s, _ := served(t, Config{}, servable(), &workers{})

	_, err := s.Serve(t.Context(), Bind{Project: projectID, Environment: "staging", Name: "pgwire"})
	require.Error(t, err)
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
