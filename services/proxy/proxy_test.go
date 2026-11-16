package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	vaultService "github.com/taubyte/tau/services/vault"
	"github.com/taubyte/tau/services/vault/vaulttest"
	"github.com/taubyte/tau/services/worker/engine"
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
)

// compiledBytes is a project with one proxy forwarding to one service, as manifests
// holds it.
func compiledBytes(t *testing.T, proxy map[string]any) []byte {
	t.Helper()

	doc := map[string]any{
		"object": map[string]any{
			"id":   projectID,
			"name": "shop",
			"service": map[string]any{
				appID: map[string]any{
					"name":   "db",
					"source": map[string]any{"kind": "image", "image": "ghcr.io/acme/postgres:16"},
					"ports":  map[string]any{"pg": map[string]any{"number": 5432}},
				},
			},
			"zone": map[string]any{
				zoneID: map[string]any{"name": "shop", "fqdn": "shop.example.com"},
			},
			"proxy": map[string]any{proxyID: proxy},
		},
		"indexes": map[string]any{
			"projects/" + projectID + "/service/db/links": []any{
				"branches/main/projects/" + projectID + "/service/" + appID},
			"projects/" + projectID + "/proxy/pgwire/links": []any{
				"branches/main/projects/" + projectID + "/proxy/" + proxyID},
			"projects/" + projectID + "/zone/shop/links": []any{
				"branches/main/projects/" + projectID + "/zone/" + zoneID},
		},
	}

	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func servable() map[string]any {
	return map[string]any{
		"name":    "pgwire",
		"service": "postgres",
		"host":    map[string]any{"kind": "generated", "name": "db"},
		"forward": map[string]any{
			"kind": "service", "name": "db", "port": "pg",
		},
	}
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

	// direct and shape are the two proxy worlds. A nil one means this worker
	// runs none, which is what a worker with no such function answers.
	direct func(*invoke.Connection, []byte) (*invoke.Direction, error)
	shape  func(specs.Address, *invoke.Stream) (*invoke.Shaping, error)
}

var errNotHere = errors.New("this worker runs no such workload")

func (*workers) Invoke(context.Context, engine.Target, *invoke.Request) (*invoke.Response, error) {
	return nil, errNotHere
}

func (*workers) Transform(context.Context, engine.Target, *invoke.Request) (*invoke.Outcome, error) {
	return nil, errNotHere
}

func (*workers) Route(context.Context, engine.Target, *invoke.Request) (*invoke.Routing, error) {
	return nil, errNotHere
}

func (*workers) Lookup(context.Context, engine.Target, invoke.Question) (*invoke.Resolution, error) {
	return nil, errNotHere
}

func (w *workers) Direct(_ context.Context, _ engine.Target, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	w.mu.Lock()
	f := w.direct
	w.mu.Unlock()

	if f == nil {
		return nil, errors.New("that worker runs no proxy router")
	}
	return f(conn, peeked)
}

func (w *workers) Shape(_ context.Context, at engine.Target, st *invoke.Stream) (*invoke.Shaping, error) {
	w.mu.Lock()
	f := w.shape
	w.mu.Unlock()

	if f == nil {
		return nil, errors.New("that worker runs no proxy transformer")
	}
	return f(at, st)
}

// asked is the last address and port this was asked to reach.
func (w *workers) asked() (specs.Address, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.at, w.port
}

func (w *workers) Conn(_ context.Context, at engine.Target, port string) (net.Conn, error) {
	w.mu.Lock()
	w.at, w.port = at, port
	err := w.err
	said := w.said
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

// cloud is what a proxy reaches, each on an instance of its own and found by
// discovery: manifests holding the project, a vault, and the worker.
type cloud struct {
	mn       *peer.Mocknet
	nodes    []*servicetest.Instance
	register *manifeststest.Register
	vault    *vaulttest.Vault
	revision uint64
}

// newCloud is a cloud deploying res, its worker w.
func newCloud(t *testing.T, res map[string]any, w *workers) *cloud {
	t.Helper()
	mn := peertest.Net(t)
	reg, vault, worker := servicetest.New(t, mn), servicetest.New(t, mn), servicetest.New(t, mn)
	c := &cloud{mn: mn, nodes: []*servicetest.Instance{reg, vault, worker}, register: manifeststest.Serve(t, reg), vault: vaulttest.Serve(t, vault)}
	workertest.Serve(t, worker, w)
	c.deploy(t, res)
	return c
}

// deploy publishes res as the project's next revision.
func (c *cloud) deploy(t *testing.T, res map[string]any) {
	t.Helper()
	c.revision++
	c.register.Publish(t, manifests.Publication{Project: projectID, Environment: "prod", Revision: c.revision, Compiled: compiledBytes(t, res)})
}

// proxy is a proxy started on an instance of its own in the cloud, its section cfg,
// the worker beside it holding held, or no worker beside it for a nil one. It sweeps
// every 20ms unless cfg says otherwise.
func (c *cloud) proxy(t *testing.T, cfg Config, held *deployments) (*Service, *warnings) {
	t.Helper()
	in := servicetest.New(t, c.mn, c.nodes...)
	if cfg.Sweep == 0 {
		cfg.Sweep = 20 * time.Millisecond
	}
	in.Configure(Name, func(into any) error {
		*into.(*hostConfig) = hostConfig{Config: cfg, CloudFqdn: cfg.CloudFqdn}
		return nil
	})
	if held != nil {
		in.Serve(engine.Protocol, held)
	}
	for _, id := range []protocol.ID{manifests.Protocol, vaultService.Protocol, engine.Protocol} {
		require.Eventually(t, func() bool { return len(in.Find(id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond, "discovery never found %s", id)
	}
	s, err := New(in.For(t, Name))
	require.NoError(t, err)
	said := &warnings{}
	s.warn = said.add
	in.Start(t, Name, s)
	return s, said
}

// served is a proxy in a cloud deploying res, with no worker beside it.
func served(t *testing.T, cfg Config, res map[string]any, w *workers) (*Service, *warnings) {
	t.Helper()
	return newCloud(t, res, w).proxy(t, cfg, nil)
}

// deployments is the worker beside a proxy: the proxies it holds, which change between
// sweeps the way a deploy makes them change, and how many sweeps asked.
type deployments struct {
	mu    sync.Mutex
	held  []engine.Proxy
	swept int
}

func (d *deployments) Proxies(context.Context) []engine.Proxy {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.swept++
	return slices.Clone(d.held)
}

func (d *deployments) set(b ...Bind) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.held = d.held[:0]
	for _, b := range b {
		d.held = append(d.held, engine.Proxy{Project: b.Project, Environment: b.Environment, Scope: b.Scope, Name: b.Name})
	}
}

// sweeps is how many sweeps have read it.
func (d *deployments) sweeps() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.swept
}

// after waits until n more sweeps have read it.
func (d *deployments) after(t *testing.T, n int) {
	t.Helper()
	from := d.sweeps()
	require.Eventually(t, func() bool { return d.sweeps() >= from+n }, 5*time.Second, 5*time.Millisecond, "the proxy stopped sweeping")
}

func (*deployments) Descriptor() service.Descriptor { return service.Descriptor{} }
func (*deployments) Start(context.Context) error    { return nil }
func (*deployments) Close() error                   { return nil }

func pgwire() Bind {
	return Bind{Project: projectID, Environment: "prod", Name: "pgwire"}
}

// serve is a proxy accepting on a listener of the test's own.
func serve(t *testing.T, res map[string]any, w *workers) (net.Listener, *warnings) {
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

func refusedBy(t *testing.T, change func(map[string]any)) {
	t.Helper()

	res := servable()
	change(res)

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
	require.True(t, strings.HasSuffix(sock.Host, ".tau.example.io"),
		"a generated name is completed by the cloud's own zone, got %q", sock.Host)
	require.True(t, strings.HasPrefix(sock.Host, "db."), "and keeps the label the author chose, got %q", sock.Host)

	require.Equal(t, []Socket{sock}, s.Serving(), "and that is what this node reports")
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

func TestAGeneratedNameWithNoCloudZoneIsReportedNowhere(t *testing.T) {
	s, said := served(t, Config{}, servable(), &workers{})

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	require.NotZero(t, sock.Port)
	require.Empty(t, sock.Host)
	require.Empty(t, s.Serving(), "nothing is published for a name that cannot be spelled")
	require.Equal(t, 1, said.len(), "and the operator is told")
}

func TestADeclaredZoneIsCompleteOnItsOwn(t *testing.T) {
	res := servable()
	res["host"] = map[string]any{
		"kind": "zone", "name": "db",
		"zone": map[string]any{"in": map[string]any{"name": zoneID}},
	}
	s, _ := served(t, Config{}, res, &workers{})

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	require.Equal(t, "db.shop.example.com", sock.Host)
}

func TestServeRefusesBeforeItBinds(t *testing.T) {
	res := servable()
	res["tls"] = map[string]any{"mode": "terminate"}
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, res, &workers{})

	_, err := s.Serve(t.Context(), pgwire())
	require.ErrorIs(t, err, ErrUnservable)
	require.Empty(t, s.Serving(), "and nothing is published")
}

func TestTheSrvLabelsFallBackToTheVocabularysDefaults(t *testing.T) {
	res := servable()
	delete(res, "service")
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, res, &workers{})

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	require.Equal(t, "pgwire", sock.Protocol, "the resource's own name, not the name it was looked up by")
	require.Equal(t, Transport, sock.Transport, "which the kind states, because no resource does")
}

func TestAProxyThatDeclaresNoHostPublishesNothing(t *testing.T) {
	res := servable()
	delete(res, "host")
	s, said := served(t, Config{CloudFqdn: "tau.example.io"}, res, &workers{})

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	require.NotZero(t, sock.Port)
	require.Empty(t, sock.Host)
	require.Empty(t, s.Serving())
	require.Equal(t, 1, said.len())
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
	refusedBy(t, func(r map[string]any) { delete(r, "forward") })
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
