package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	placements "github.com/taubyte/tau/services/placement"
	"github.com/taubyte/tau/services/placement/placementtest"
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
	acmeID    = "5b0e6f43-1c2d-4c4e-9a51-6f0f3c1d2e7a"
	givenID   = "9e7d1a52-3b4c-4d6e-8f70-1a2b3c4d5e6f"
)

// compiledBytes is a project with one proxy forwarding to one service, as manifests
// holds it; with no proxy, the project without it.
func compiledBytes(t *testing.T, proxy map[string]any) []byte {
	t.Helper()

	zone := map[string]any{"name": "shop", "fqdn": "shop.example.com"}
	if label, ok := proxy[injectedAs].(string); ok {
		proxy = maps.Clone(proxy)
		delete(proxy, injectedAs)
		entry := map[string]any{"name": label, "to": map[string]any{"kind": "proxy", "proxy": proxy["name"]}}
		if srv, ok := proxy[injectedSpeaking].(string); ok {
			delete(proxy, injectedSpeaking)
			entry["srv"] = srv
		}
		zone["inject"] = []any{entry}
	}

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
				zoneID: zone,
			},
			"certificate": map[string]any{
				acmeID:  map[string]any{"name": "ordered", "names": []any{"db.shop.example.com"}, "source": "acme"},
				givenID: map[string]any{"name": "given", "names": []any{"db.shop.example.com"}, "source": "provided"},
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
			"projects/" + projectID + "/certificate/ordered/links": []any{
				"branches/main/projects/" + projectID + "/certificate/" + acmeID},
			"projects/" + projectID + "/certificate/given/links": []any{
				"branches/main/projects/" + projectID + "/certificate/" + givenID},
		},
	}

	if proxy == nil {
		delete(doc["object"].(map[string]any), "proxy")
		delete(doc["indexes"].(map[string]any), "projects/"+projectID+"/proxy/pgwire/links")
	} else {
		at := "branches/main/projects/" + projectID + "/proxy/" + proxyID
		indexes := doc["indexes"].(map[string]any)
		indexes["generated/"+projectID+"/pgwire/links"] = []any{at}
		if inject, ok := zone["inject"].([]any); ok {
			label := inject[0].(map[string]any)["name"].(string)
			indexes["hosts/"+projectID+"/com.example.shop."+label+"/links"] = []any{at, "branches/main/projects/" + projectID + "/zone/" + zoneID}
		}
	}

	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	return raw
}

// injectedAs is where a test says the project's zone injects a name onto its proxy:
// compiledBytes moves it onto the zone, where a compiled project holds it.
const injectedAs = "\x00injected as"

// injectedSpeaking is the SRV label that entry gives it.
const injectedSpeaking = "\x00injected speaking"

// injected is res with the project's zone injecting label onto it.
func injected(res map[string]any, label string) map[string]any {
	res[injectedAs] = label
	return res
}

// speaking is res injected as label, the zone publishing it under srv.
func speaking(res map[string]any, label, srv string) map[string]any {
	res[injectedSpeaking] = srv
	return injected(res, label)
}

func servable() map[string]any {
	return map[string]any{
		"name":    "pgwire",
		"service": "postgres",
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

	// direct and authorize are the two proxy worlds. A nil one means this worker
	// runs none, which is what a worker with no such function answers.
	direct    func(*invoke.Connection, []byte) (*invoke.Direction, error)
	authorize func(specs.Address, *invoke.Connection) (*invoke.Verdict, error)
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

func (w *workers) Authorize(_ context.Context, at engine.Target, conn *invoke.Connection) (*invoke.Verdict, error) {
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
// discovery: manifests holding the project, the worker, and placement once
// placing has added it.
type cloud struct {
	mn        *peer.Mocknet
	nodes     []*servicetest.Instance
	register  *manifeststest.Register
	placement *placementtest.Placement
	revision  uint64
}

// newCloud is a cloud deploying res, its worker w.
func newCloud(t *testing.T, res map[string]any, w *workers) *cloud {
	t.Helper()
	mn := peertest.Net(t)
	reg, worker := servicetest.New(t, mn), servicetest.New(t, mn)
	c := &cloud{mn: mn, nodes: []*servicetest.Instance{reg, worker}, register: manifeststest.Serve(t, reg)}
	workertest.Serve(t, worker, w)
	c.deploy(t, res)
	return c
}

// cloudZone is the zone the tests' cloud generates names in, and placed is where
// the project's deployment sits in it.
const cloudZone = "tau.example.io"

var placed = specs.Place{Project: "shop", Environment: "prod", Org: "acme", Cloud: cloudZone}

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
func generatedName(t *testing.T, res map[string]any) string {
	t.Helper()
	p, err := specs.Load(compiledBytes(t, res))
	require.NoError(t, err)
	for _, h := range p.Hosts() {
		if h.Generated && h.Kind == specs.KindProxy && h.Name == res["name"] {
			return h.In(placed)
		}
	}
	t.Fatalf("%s has no generated name", res["name"])
	return ""
}

// deploy publishes res as the project's next revision, with the names a deploy
// gives it.
func (c *cloud) deploy(t *testing.T, res map[string]any) {
	t.Helper()
	c.revision++
	compiled := compiledBytes(t, res)
	c.register.Publish(t, manifests.Publication{Project: projectID, Environment: "prod", Revision: c.revision, Compiled: compiled, Hosts: hostsOf(t, compiled)})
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

// proxy is a proxy started on an instance of its own in the cloud, its section cfg.
// It sweeps every 20ms unless cfg says otherwise.
func (c *cloud) proxy(t *testing.T, cfg Config) (*Service, *warnings) {
	t.Helper()
	in := servicetest.New(t, c.mn, c.nodes...)
	if cfg.Sweep == 0 {
		cfg.Sweep = 20 * time.Millisecond
	}
	in.Configure(Name, func(into any) error {
		*into.(*hostConfig) = hostConfig{Config: cfg, CloudFqdn: cfg.CloudFqdn}
		return nil
	})
	found := []protocol.ID{manifests.Protocol, engine.Protocol}
	if c.placement != nil {
		found = append(found, placements.Protocol)
	}
	for _, id := range found {
		require.Eventually(t, func() bool { return len(in.Find(id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond, "discovery never found %s", id)
	}
	s, err := New(in.For(t, Name))
	require.NoError(t, err)
	said := &warnings{}
	s.warn = said.add
	in.Start(t, Name, s)
	return s, said
}

// served is a proxy in a cloud deploying res, with no placement to say what it
// carries.
func served(t *testing.T, cfg Config, res map[string]any, w *workers) (*Service, *warnings) {
	t.Helper()
	return newCloud(t, res, w).proxy(t, cfg)
}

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
	require.True(t, strings.HasPrefix(sock.Host, "pgwire."), "and is the proxy's own name, got %q", sock.Host)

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

func TestANameAZoneInjectsIsCompleteOnItsOwn(t *testing.T) {
	s, _ := served(t, Config{}, injected(servable(), "db"), &workers{})

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	require.Equal(t, "db.shop.example.com", sock.Host)
	require.Equal(t, "postgres", sock.Protocol, "an entry naming no service leaves the proxy's own")
}

func TestTheZoneInjectingANameSaysWhatItSpeaks(t *testing.T) {
	res := speaking(servable(), "db", "postgresql")
	s, _ := served(t, Config{}, res, &workers{})

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	require.Equal(t, "db.shop.example.com", sock.Host)
	require.Equal(t, "postgresql", sock.Protocol, "published as _postgresql._tcp.db.shop.example.com")
	require.Equal(t, Transport, sock.Transport)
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
