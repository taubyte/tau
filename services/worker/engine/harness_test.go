package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/proto/codec"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/object"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifestsService "github.com/taubyte/tau/services/manifests"
	manifests "github.com/taubyte/tau/services/manifests/client"
	worker "github.com/taubyte/tau/services/worker/client"

	"github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1/workerv1connect"
)

// harness is a worker over a real manifests holding a tcc-compiled project, with a
// fake tier recording what it was asked to start.
type harness struct {
	Worker    *Service
	Manifests *countingManifests
	Runtime   *fakeRuntime
	Client    workerv1connect.WorkerServiceClient

	CallerHost host.Host
	ServerHost host.Host
	caller     peer.Node

	mn    *peer.Mocknet
	clock *fakeClock
}

// newHarness is a fully composed node: the fixture needs both the artifact and the
// secret seams. Tests about the refusals use newBareHarness.
func newHarness(t testing.TB, opts ...Option) *harness {
	t.Helper()
	return newHarnessWith(t, Config{}, opts...)
}

// resolvers are the seams a fully composed node fills in.
func resolvers() []Option {
	return []Option{
		WithArtifacts(artifactFunc(func(_ context.Context, project, environment, kind, id string) (string, error) {
			return "registry/" + project + "/" + environment + "/" + kind + "@sha256:" + id, nil
		})),
	}
}

func newHarnessWith(t testing.TB, cfg Config, opts ...Option) *harness {
	t.Helper()
	return build(t, cfg, append(resolvers(), opts...)...)
}

// newBareHarness has no artifact resolver, so a resource the platform builds is refused.
func newBareHarness(t testing.TB, opts ...Option) *harness {
	t.Helper()
	return build(t, Config{}, opts...)
}

func build(t testing.TB, cfg Config, opts ...Option) *harness {
	t.Helper()

	store := manifestsService.NewMemStore()
	reg, err := manifestsService.NewState(manifestsService.WithStore(store))
	require.NoError(t, err)

	_, err = reg.Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t),
	})
	require.NoError(t, err)

	counting := &countingManifests{State: reg}
	// Two of the tiers, named by the package types they run, so a package's type
	// decides which runs a resource.
	rt := &fakeRuntime{name: "oci"}
	wasm := &fakeRuntime{name: "wasm"}

	pool, err := invoke.NewPool(invoke.WithRuntime(rt, wasm))
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })

	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	mn := peertest.Net(t)
	serverNode := newNode(t, mn)
	callerNode := newNode(t, mn)
	server, caller := serverNode.Host(), callerNode.Host()

	s, err := New(server, cfg, append([]Option{
		WithManifests(counting),
		WithPool(pool),
		WithClock(clock.Now),
	}, opts...)...)
	require.NoError(t, err)
	require.NoError(t, s.Start(t.Context()))
	t.Cleanup(func() { s.Close() })

	c, err := rpc.NewClient(caller, server.ID(), Protocol)
	require.NoError(t, err)
	t.Cleanup(c.Close)

	// Both tiers record into the same place, so a test asserts on what was
	// started without knowing which tier the config chose.
	wasm.shared = rt

	return &harness{
		Worker:    s,
		Manifests: counting,
		Runtime:   rt,
		Client:    workerv1connect.NewWorkerServiceClient(c.HTTP(), c.URL(), codec.Option()),

		CallerHost: caller,
		ServerHost: server,
		caller:     callerNode,

		mn:    mn,
		clock: clock,
	}
}

// newWorkerClient is the worker's client as the caller's node reaches this worker.
func newWorkerClient(t testing.TB, h *harness) *worker.Client {
	t.Helper()
	return newWorkerClientTo(t, h, h.ServerHost.ID())
}

// newWorkerClientTo is the worker's client as the caller's node reaches the worker on
// at, the only one its discovery finds.
func newWorkerClientTo(t testing.TB, h *harness, at libp2ppeer.ID) *worker.Client {
	t.Helper()
	c, err := worker.New(service.Calling(h.caller, finds{at}, rpc.Retry{}))
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// finds is discovery that finds one worker, and nothing serving anything else.
type finds struct{ worker libp2ppeer.ID }

func (f finds) Find(id protocol.ID) discovery.Resolver {
	if id == Protocol {
		return discovery.Static(f.worker)
	}
	return discovery.Static()
}

func newNode(t testing.TB, mn *peer.Mocknet) peer.Node {
	t.Helper()
	n := mn.Mock(t.Context())
	t.Cleanup(n.Close)
	require.NoError(t, mn.LinkAll())
	return n
}

func newHost(t testing.TB, mn *peer.Mocknet) host.Host {
	t.Helper()
	return newNode(t, mn).Host()
}

// compiled is tcc compiling the vocabulary's own fixture, marshalled the way
// the plm service publishes it.
func compiled(t testing.TB) []byte {
	t.Helper()

	return encoded(t, servable(t, catalogue(t)))
}

// encoded is a compiled object as the bytes manifests holds.
func encoded(t testing.TB, c *pb.Compiled) []byte {
	t.Helper()
	b, err := specs.Encode(c)
	require.NoError(t, err)
	return b
}

// mapped is a compile as its message.
func mapped(t testing.TB, obj object.Object[object.Refrence]) *pb.Compiled {
	t.Helper()
	c, err := specs.Map(obj)
	require.NoError(t, err)
	return c
}

// catalogue is the fixture compiled and nothing else: what an author wrote,
// including what this cloud refuses.
func catalogue(t testing.TB) *pb.Compiled {
	t.Helper()

	c, err := schema.New(
		schema.WithLocal("../../../pkg/tcc/taubyte/v2/fixtures/basic"),
		schema.WithBranch("main"),
		schema.WithProject("shop"))
	require.NoError(t, err)

	obj, _, err := c.Compile(context.Background())
	require.NoError(t, err)
	return mapped(t, obj)
}

// publishedDocs is a project of its own, compiled by tcc from the documents given and
// published as shop/prod, for a test about something the fixture does not hold.
func publishedDocs(t testing.TB, docs map[string]string) *manifestsService.State {
	t.Helper()

	reg, err := manifestsService.NewState(manifestsService.WithStore(manifestsService.NewMemStore()))
	require.NoError(t, err)
	_, err = reg.Publish(t.Context(), manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: encoded(t, compiledDocs(t, docs))})
	require.NoError(t, err)
	return reg
}

// compiledDocs is a project of its own, compiled by tcc from the documents given.
func compiledDocs(t testing.TB, docs map[string]string) *pb.Compiled {
	t.Helper()

	fs := fsys.NewMem()
	require.NoError(t, fs.WriteFile("/project.yaml",
		[]byte("name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n"), 0o644))
	for path, doc := range docs {
		require.NoError(t, fs.WriteFile(path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch("main"), schema.WithProject("shop"))
	require.NoError(t, err)
	obj, _, err := c.Compile(context.Background())
	require.NoError(t, err)
	return mapped(t, obj)
}

// authored is the resource of kind called "it", as an author declares it in
// body, compiled with the documents beside it. A document carries no id: each is
// given its own, from its path.
func authored(t testing.TB, kind, body string, beside ...string) specs.Resource {
	t.Helper()
	docs := map[string]string{"/" + kind + "/it.yaml": body}
	for i := 0; i+1 < len(beside); i += 2 {
		docs[beside[i]] = beside[i+1]
	}
	for path, doc := range docs {
		if !strings.HasSuffix(path, ".yaml") || path == "/project.yaml" {
			continue
		}
		docs[path] = "id: " + uuid.NewSHA1(uuid.NameSpaceURL, []byte(path)).String() + "\n" + doc
	}
	p, err := specs.Of(compiledDocs(t, docs))
	require.NoError(t, err)
	r, _, err := p.Resource(nil, kind, "it")
	require.NoError(t, err)
	return r
}

// servable removes what this cloud refuses of the fixture's services (instance
// ceilings, liveness checks, a readiness function, a registry credential), so tests
// can exercise ports, grants, scopes and the cache. unserved_test asserts the
// refusals against the untouched fixture.
func servable(t testing.TB, c *pb.Compiled) *pb.Compiled {
	t.Helper()
	root := c.GetObject()
	require.NotEmpty(t, root.GetService())

	// a registry credential is the package's, which every workload naming it carries
	for _, pkg := range root.GetPackage() {
		if source := pkg.GetSource(); source != nil {
			source.ImagePullSecret = ""
		}
	}
	for _, svc := range root.GetService() {
		// the check goes; the failure count the compile writes for every service stays
		svc.Liveness = &pb.ServiceLiveness{Failures: svc.GetLiveness().Failures}
		if svc.GetReadiness().GetKind() == specs.ServiceReadinessKindFunction {
			svc.Readiness = nil
		}
	}
	return c
}

// countingManifests is manifests with a tally, so a test can say how many
// times a whole compiled project crossed the wire.
type countingManifests struct {
	*manifestsService.State

	mu       sync.Mutex
	resolves int
	objects  int
	broken   bool
}

func (r *countingManifests) breakObjects(broken bool) {
	r.mu.Lock()
	r.broken = broken
	r.mu.Unlock()
}

func (r *countingManifests) Resolve(ctx context.Context, project, environment string) (manifests.Pointer, error) {
	r.mu.Lock()
	r.resolves++
	r.mu.Unlock()
	return r.State.Resolve(ctx, project, environment)
}

func (r *countingManifests) Object(ctx context.Context, id manifests.ObjectID) ([]byte, error) {
	r.mu.Lock()
	r.objects++
	broken := r.broken
	r.mu.Unlock()
	if broken {
		return nil, errUnreachable
	}
	return r.State.Object(ctx, id)
}

var errUnreachable = errors.New("manifests is unreachable")

func (r *countingManifests) counts() (resolves, objects int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resolves, r.objects
}

// fakeRuntime records what it was asked to start and answers with the spec, so
// a test reads back exactly what the config produced.
type fakeRuntime struct {
	name string

	// shared points a second tier at the first one's record, so both tiers'
	// starts land in one place.
	shared *fakeRuntime

	mu      sync.Mutex
	started []invoke.Spec
}

func (r *fakeRuntime) Name() string { return r.name }

func (r *fakeRuntime) Start(_ context.Context, spec invoke.Spec) (invoke.Instance, error) {
	sink := r
	if r.shared != nil {
		sink = r.shared
	}
	sink.mu.Lock()
	sink.started = append(sink.started, spec)
	sink.mu.Unlock()
	body, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	return &fakeInstance{spec: spec, body: body}, nil
}

func (r *fakeRuntime) specs() []invoke.Spec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]invoke.Spec(nil), r.started...)
}

// fakeInstance answers with the spec it was started from, encoded once: a spec never
// changes for an instance.
type fakeInstance struct {
	spec invoke.Spec
	body []byte
}

func (i *fakeInstance) Serve(_ context.Context, req *invoke.Request) (*invoke.Response, error) {
	return &invoke.Response{
		Status:  200,
		Headers: map[string][]string{"X-Path": {req.Path}},
		Body:    i.body,
	}, nil
}

func (i *fakeInstance) Close() error { return nil }

// Dial stands in for a workload's listening socket, echoing what it is sent
// uppercased. A real socket rather than net.Pipe, since the splice under test needs
// half-close.
func (i *fakeInstance) Dial(_ context.Context, port string) (net.Conn, error) {
	if port == "nope" {
		return nil, errors.New("no port by that name")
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
		if port == "greet" {
			// Answers without waiting to be spoken to, which separates "the
			// splice carries nothing" from "the splice never saw the EOF that
			// makes this workload answer".
			c.Write([]byte("HELLO"))
			return
		}
		body, _ := io.ReadAll(c)
		c.Write([]byte(strings.ToUpper(port + ":" + string(body))))
	}()

	return net.Dial("tcp", l.Addr().String())
}

// fakeClock is read on every resolve, from every core in a parallel benchmark, so a
// read takes no lock.
type fakeClock struct {
	at atomic.Pointer[time.Time]
}

func (c *fakeClock) Now() time.Time {
	return *c.at.Load()
}

func (c *fakeClock) advance(d time.Duration) {
	for {
		was := c.at.Load()
		next := was.Add(d)
		if c.at.CompareAndSwap(was, &next) {
			return
		}
	}
}

func newFakeClock(at time.Time) *fakeClock {
	c := &fakeClock{}
	c.at.Store(&at)
	return c
}
