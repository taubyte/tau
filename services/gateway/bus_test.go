package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/pkg/bus"
	"github.com/taubyte/tau/pkg/specs"
	gatewayclient "github.com/taubyte/tau/services/gateway/client"
)

// The browser half of messaging: a page attaches, receives what is published, and
// publishes back, with nothing deployed beside it.

// busNamed is the fqdn a bus in the fixture answers on, as manifests was
// told it. The fixture holds two: `presence` with no instances block, which is
// the shape this service can serve, and `chat` with a validator, which it
// refuses.
// busCloud is the zone the bus tests' cloud generates names in.
const busCloud = "tau.example.io"

func busNamed(t testing.TB, name, cloud string) (fqdn, id string) {
	t.Helper()

	p, err := specs.Load(compiled(t))
	require.NoError(t, err)

	// THE NAME BELONGS TO THE GATEWAY THAT ROUTES TO IT. A bus owns no host, so
	// finding one means finding the route that names it as its handler -- which
	// is the same walk the service does, from the other end.
	for _, h := range p.Hosts() {
		if h.Kind != "gateway" {
			continue
		}
		gw, _, err := p.Resource(h.Scope, h.Kind, h.Name)
		if err != nil {
			continue
		}
		if !slices.ContainsFunc(specs.ReadGateway(gw).Routes, func(r specs.GatewayRoutesEntry) bool {
			return r.Handler.Kind == busKind && r.Handler.Name == name
		}) {
			continue
		}
		_, resolved, err := p.Resource(h.Scope, busKind, name)
		require.NoError(t, err)

		fqdn = h.Fqdn
		if h.Generated && cloud != "" {
			fqdn = h.In(placed(cloud))
		}
		return fqdn, resolved
	}
	t.Fatalf("no gateway route names a bus called %q", name)
	return "", ""
}

// listen serves this gateway on a real socket, because a websocket needs one: a
// httptest.ResponseRecorder cannot be hijacked, which is exactly the property
// crossing.Hijack exists to pass through.
func (h *harness) listen(t testing.TB) string {
	t.Helper()
	srv := httptest.NewServer(h.Gateway.Handler())
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// handshake is a browser's websocket handshake and what it was answered.
type handshake struct {
	conn *websocket.Conn
	res  *http.Response
	err  error
}

// dial is a browser's handshake with the gateway listening at addr, for host at
// path, sent again as again says.
func (h *harness) dial(t testing.TB, addr, host, path string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	got := again(t, h, func() (handshake, int) {
		conn, res, err := websocket.DefaultDialer.Dial("ws://"+addr+path, http.Header{"Host": []string{host}})
		if res == nil {
			return handshake{conn, res, err}, 0
		}
		return handshake{conn, res, err}, res.StatusCode
	})
	return got.conn, got.res, got.err
}

// upgraded is the gateway's answer to the handshake upgradeRequest makes for host at
// path, sent again as again says.
func (h *harness) upgraded(t testing.TB, host, path string) *httptest.ResponseRecorder {
	t.Helper()
	return h.answered(t, func() *http.Request {
		r := upgradeRequest(host)
		r.URL.Path = path
		return r
	})
}

// upgradeRequest is what a browser's handshake looks like, for the refusals
// that are answered before any hijack happens.
func upgradeRequest(host string) *http.Request {
	r := httptestRequest(http.MethodGet, "/", host)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-Websocket-Version", "13")
	r.Header.Set("Sec-Websocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	return r
}

// workload is a workload on another node of the harness's network attached to the
// bus at handle, as a workload's grant attaches it.
func (h *harness) workload(t testing.TB, handle string) bus.Attachment {
	t.Helper()
	in := h.instance(t)
	b := bus.On(in.Node, servicetest.As(in, "workload").Cloud())
	t.Cleanup(func() { b.Close() })
	at, err := b.Attach(t.Context(), handle)
	require.NoError(t, err)
	t.Cleanup(func() { at.Close() })
	return at
}

// attached is whether the gateway's node has joined the bus at handle.
func (h *harness) attached(handle string) bool {
	return slices.Contains(h.in.Messaging().GetTopics(), bus.Topic(servicetest.As(h.in, gatewayclient.Descriptor.Name).Cloud(), handle))
}

// heard is what the next message at at is.
func heard(t testing.TB, at bus.Attachment) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	m, err := at.Next(ctx)
	require.NoError(t, err)
	return string(m)
}

// read is the next message conn reads.
func read(t testing.TB, conn *websocket.Conn) string {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, message, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, websocket.BinaryMessage, kind)
	return string(message)
}

// meets is a browser at fqdn on h, and a workload attached to handle, once a message
// the workload publishes reaches the browser: the two are on one topic.
func meets(t testing.TB, h *harness, fqdn, path, handle string) (*websocket.Conn, bus.Attachment) {
	t.Helper()
	conn, res, err := h.dial(t, h.listen(t), fqdn, path)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
	t.Cleanup(func() { conn.Close() })
	at := h.workload(t, handle)
	got := make(chan string, 1)
	go func() {
		conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		if _, m, err := conn.ReadMessage(); err == nil {
			got <- string(m)
		}
	}()
	require.Eventually(t, func() bool {
		require.NoError(t, at.Publish(t.Context(), []byte("someone came online")))
		select {
		case m := <-got:
			require.Equal(t, "someone came online", m)
			return true
		case <-time.After(100 * time.Millisecond):
			return false
		}
	}, 20*time.Second, 10*time.Millisecond, "the browser and the workload never met")
	return conn, at
}

func TestABrowserGetsWhatIsPublishedToTheBus(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: busCloud})
	fqdn, id := busNamed(t, "presence", busCloud)
	meets(t, h, fqdn, "/", specs.Handle("shop", "prod", id))
}

// The handle a browser attaches to is the one a workload's grant names: what one
// publishes the other receives, both ways.
func TestABrowserPublishesToTheBusAWorkloadIsOn(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: busCloud})
	fqdn, id := busNamed(t, "presence", busCloud)
	conn, at := meets(t, h, fqdn, "/", specs.Handle("shop", "prod", id))

	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, []byte("i am here")))
	for heard(t, at) != "i am here" {
	}
}

func TestABusIsReachedAtItsGeneratedName(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: "tau.example.io"})
	fqdn, _ := busNamed(t, "presence", "tau.example.io")
	require.True(t, strings.HasSuffix(fqdn, ".tau.example.io"))

	conn, res, err := h.dial(t, h.listen(t), fqdn, "/")
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
	conn.Close()
}

func TestAPlainRequestToABusIsToldToUpgrade(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: busCloud})
	fqdn, _ := busNamed(t, "presence", busCloud)

	w := h.answered(t, func() *http.Request { return httptestRequest(http.MethodGet, "/", fqdn) })
	require.Equal(t, http.StatusUpgradeRequired, w.Code)
	require.Contains(t, w.Body.String(), "websocket")
}

func TestAnInstanceOfABusIsAttachedToByPath(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: busCloud})
	fqdn, id := busNamed(t, "chat", busCloud)

	// The instance is part of the handle, so a workload publishing to chat/room-42
	// meets this browser.
	meets(t, h, fqdn, "/room-42", specs.Handle("shop", "prod", id)+"/room-42")

	// AND THE VALIDATOR WAS ASKED FIRST, on a worker over p2p, which is this kind's
	// only inbound control: the instance name is the caller's, so the project has to
	// have a point at which it says no.
	require.Equal(t, []string{"room-42"}, h.Workers.seenInstances())
	require.Equal(t, "/shop/may-open", h.Workers.settings()[0][specs.InstancesKeyValidator])
}

func TestAnInstanceTheValidatorRefusedIsNotAttached(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: busCloud})
	h.Workers.mu.Lock()
	h.Workers.refuse = errors.New("may-open refused it")
	h.Workers.mu.Unlock()
	fqdn, id := busNamed(t, "chat", busCloud)

	w := h.upgraded(t, fqdn, "/room-42")

	require.Equal(t, http.StatusForbidden, w.Code)
	require.False(t, h.attached(specs.Handle("shop", "prod", id)+"/room-42"), "nothing was subscribed to")

	// AND THE REFUSAL SAYS NOTHING ABOUT THE DEPLOYMENT. Naming the function
	// would describe somebody's project to anyone who asked.
	require.NotContains(t, w.Body.String(), "may-open")
}

// cutOff is a validator the network keeps from answering.
type cutOff struct{ Admits }

func (cutOff) AdmitInstance(context.Context, string, map[string]string, string) error {
	return connect.NewError(connect.CodeUnavailable, errors.New("stream reset"))
}

// A validator the network kept from answering has refused nothing: the browser is
// told to come back, and not that its instance was refused.
func TestAnInstanceWhoseValidatorCannotBeAskedIsNotRefused(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: busCloud})
	h.Gateway.admits = cutOff{h.Gateway.admits}
	fqdn, id := busNamed(t, "chat", busCloud)

	w := recorder()
	r := upgradeRequest(fqdn)
	r.URL.Path = "/room-42"
	h.Gateway.Handler().ServeHTTP(w, r)

	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.False(t, h.attached(specs.Handle("shop", "prod", id)+"/room-42"), "nothing was subscribed to")
}

func TestABusIsAddressedTheWayItsBlockSaysItIs(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: busCloud})

	many, manyID := busNamed(t, "chat", busCloud)
	w := h.upgraded(t, many, "/")
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Contains(t, w.Body.String(), "holds many instances")

	one, oneID := busNamed(t, "presence", busCloud)
	w = h.upgraded(t, one, "/room-42")
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Contains(t, w.Body.String(), "holds one topic")

	require.False(t, h.attached(specs.Handle("shop", "prod", manyID)))
	require.False(t, h.attached(specs.Handle("shop", "prod", oneID)+"/room-42"))
}

func TestAPathWithTwoSegmentsIsNotAnInstance(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: busCloud})
	fqdn, id := busNamed(t, "chat", busCloud)

	w := h.upgraded(t, fqdn, "/room-42/sub")

	require.Equal(t, http.StatusNotFound, w.Code)
	require.False(t, h.attached(specs.Handle("shop", "prod", id)+"/room-42/sub"))
}

// What a browser attached to a bus sent and was sent is metered when it leaves.
func TestAnAttachmentIsMeteredAsAnAttach(t *testing.T) {
	m := &meter{}
	h := newHarnessWith(t, compiled(t), Config{CloudFqdn: busCloud}, setup{meter: m})
	fqdn, id := busNamed(t, "presence", busCloud)
	conn, at := meets(t, h, fqdn, "/", specs.Handle("shop", "prod", id))

	// The browser is sent what it publishes too: a bus is n:n.
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, []byte("abc")))
	for heard(t, at) != "abc" {
	}
	for read(t, conn) != "abc" {
	}
	conn.Close()

	var ev Accounted
	require.Eventually(t, func() bool {
		for _, e := range m.recorded() {
			if e.Op == OpAttach {
				ev = e
				return true
			}
		}
		return false
	}, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, http.StatusSwitchingProtocols, ev.Status)
	require.Equal(t, "shop", ev.Project)
	require.Equal(t, "prod", ev.Environment)
	require.EqualValues(t, 3, ev.In)
	require.GreaterOrEqual(t, ev.Out, int64(len("someone came online")+len("abc")), "what reached it, its own message included")
}

func TestAnUpgradeAtANameWithNoBusIsARequest(t *testing.T) {
	h := newHarness(t, Config{CloudFqdn: busCloud})

	w := h.upgraded(t, "ask.example.com", "/")
	require.Equal(t, http.StatusMethodNotAllowed, w.Code, "`ask` is POST-only, which is the route answering")
	require.Empty(t, h.in.Messaging().GetTopics(), "and nothing was attached for it")
}
