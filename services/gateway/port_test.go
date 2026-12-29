package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	worker "github.com/taubyte/tau/services/worker/client"
)

func TestARouteThatNamesAPortIsDeliveredOverIt(t *testing.T) {
	h := newHarness(t, Config{})

	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout/cart", "an order")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "http", w.Header().Get("X-Port"), "the route's port, by name")
	require.Equal(t, "service/api", w.Header().Get("X-Served"))
	require.Equal(t, "/checkout/cart", w.Body.String())

	seen := h.Workers.seen()
	require.Len(t, seen, 1)
	require.Equal(t, "http", seen[0].port)
	require.Equal(t, "an order", string(seen[0].req.Body), "the body travels over the connection")
}

func TestARouteThatNamesNoPortIsInvoked(t *testing.T) {
	h := newHarness(t, Config{})

	w := h.do(t, http.MethodPost, "http://ask.example.com/", "a question")
	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, w.Header().Get("X-Port"))
	require.Empty(t, h.Workers.seen()[0].port)
}

func TestAPortThatCannotBeReachedIsAFailedRoute(t *testing.T) {
	h := newHarness(t, Config{})
	h.Workers.fail(errors.New("api declares no port called http"))

	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout", "")
	require.GreaterOrEqual(t, w.Code, 500)
}

// hangUp is a workload whose port accepts and closes; a delivery over a port asks
// the workers nothing else.
type hangUp struct{ Workers }

func (*hangUp) Conn(context.Context, worker.Callee, string) (net.Conn, error) {
	client, workload := net.Pipe()
	workload.Close()
	return client, nil
}

func TestAWorkloadThatHangsUpIsAnError(t *testing.T) {
	log := &said{}
	s := &Service{workers: &hangUp{}, logger: log}
	api := worker.Callee{Address: specs.Address{Kind: "service", Name: "api"}}

	type testCase struct {
		req  *invoke.Request
		said string
	}
	for _, c := range []testCase{
		{&invoke.Request{}, `service/api on port "metrics"`},
		{&invoke.Request{Method: "BAD METHOD"}, "not a method HTTP can carry"},
	} {
		w := httptest.NewRecorder()
		relay := &relayed{s: s, w: w, billed: &crossing{w: w}, at: api, port: "metrics"}
		relay.serve(t.Context(), httptest.NewRequest(http.MethodGet, "/", nil), c.req, false)

		require.Equal(t, http.StatusBadGateway, w.Code)
		lines := log.said()
		require.Contains(t, lines[len(lines)-1], c.said)
	}
}

// resetPort is a workload's port whose stream the network resets once head is read.
type resetPort struct {
	Workers
	head string
}

func (r *resetPort) Conn(context.Context, worker.Callee, string) (net.Conn, error) {
	client, _ := net.Pipe()
	return &cutHead{Conn: client, head: []byte(r.head)}, nil
}

// cutHead reads head, then the reset; what is written to it goes nowhere.
type cutHead struct {
	net.Conn
	head []byte
}

func (c *cutHead) Read(p []byte) (int, error) {
	if len(c.head) == 0 {
		return 0, network.ErrReset
	}
	n := copy(p, c.head)
	c.head = c.head[n:]
	return n, nil
}

func (*cutHead) Write(p []byte) (int, error) { return len(p), nil }

// An answer the network cut in its head is the network's failure, not a malformed
// answer from the workload: net/http reads a head cut mid-line as one missing a colon.
func TestAnAnswerTheNetworkCutInItsHeadIsUnavailable(t *testing.T) {
	log := &said{}
	s := &Service{workers: &resetPort{head: "HTTP/1.1 200 OK\r\nX-Served"}, logger: log}
	api := worker.Callee{Address: specs.Address{Kind: "service", Name: "api"}}

	w := httptest.NewRecorder()
	relay := &relayed{s: s, w: w, billed: &crossing{w: w}, at: api, port: "http"}
	relay.serve(t.Context(), httptest.NewRequest(http.MethodGet, "/", nil), &invoke.Request{Method: http.MethodGet, Path: "/"}, false)

	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.True(t, mentions(log.said(), "stream reset"), "the reset is the reason given")
}

// A port the network reset while the client was still sending is the network's
// failure too. The gateway ending the client's body as it gives up is not the client
// going away.
func TestAPortResetAsTheClientSendsIsUnavailable(t *testing.T) {
	log := &said{}
	s := &Service{workers: &resetPort{}, logger: log}
	api := worker.Callee{Address: specs.Address{Kind: "service", Name: "api"}}
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relay := &relayed{s: s, w: w, billed: &crossing{w: w}, at: api, port: "http"}
		relay.serve(r.Context(), r, &invoke.Request{Method: http.MethodPost, Path: "/"}, true)
	}))
	t.Cleanup(edge.Close)

	body, sending := io.Pipe()
	t.Cleanup(func() { sending.Close() })
	go sending.Write(make([]byte, 64<<10))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, edge.URL, body)
	require.NoError(t, err)
	res, err := edge.Client().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()

	require.Equal(t, http.StatusServiceUnavailable, res.StatusCode)
	require.True(t, mentions(log.said(), "stream reset"), "the reset is the reason given")
}

// streaming is the basic fixture with shop's checkout route taking GET as well as
// POST and no transformer before it, so a body sent there streams to the port, and
// no rate limit, so a benchmark is not measuring refusals.
func streaming(t testing.TB) []byte {
	t.Helper()
	return shopCaching(t, nil)
}

// keepingShop is streaming with shop keeping its answers for a minute.
func keepingShop(t testing.TB) []byte {
	t.Helper()
	ttl := int64(time.Minute)
	return shopCaching(t, &pb.GatewayCaching{Ttl: &ttl})
}

func shopCaching(t testing.TB, caching *pb.GatewayCaching) []byte {
	t.Helper()
	c := decoded(t, compiled(t))
	var found bool
	for _, gw := range c.GetObject().GetGateway() {
		if gw.GetName() != "shop" {
			continue
		}
		found = true
		gw.Transformer, gw.Caching, gw.RateLimit = "", caching, nil
		for _, route := range gw.GetRoutes() {
			route.Methods = []string{http.MethodGet, http.MethodPost}
		}
	}
	require.True(t, found)
	return encoded(t, c)
}

// serve answers every port a route names with workload, on a socket of its own.
func (h *harness) serve(t testing.TB, workload http.Handler) {
	t.Helper()
	srv := httptest.NewServer(workload)
	t.Cleanup(srv.Close)
	h.Workers.mu.Lock()
	h.Workers.listening = srv.Listener.Addr().String()
	h.Workers.mu.Unlock()
}

// edge is the gateway on a socket of its own, as the internet reaches it.
func (h *harness) edge(t testing.TB) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h.Gateway.Handler())
	t.Cleanup(srv.Close)
	return srv
}

// ask sends one request through edge to shop.example.com. An answer the gateway could
// not give now, a 503, is errUnavailable.
func ask(t testing.TB, edge *httptest.Server, method, path string, body io.Reader) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, edge.URL+path, body)
	require.NoError(t, err)
	req.Host = "shop.example.com"
	res, err := edge.Client().Do(req)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode == http.StatusServiceUnavailable {
		return nil, errUnavailable
	}
	return res, nil
}

// holding answers a first line, then holds the rest of its answer until it is
// released, and ends it with a trailer.
type holding struct{ release, finished chan struct{} }

func newHolding() *holding {
	return &holding{release: make(chan struct{}), finished: make(chan struct{})}
}

func (h *holding) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer close(h.finished)
	w.Header().Set("Trailer", "X-Ended")
	w.Header().Set("X-Workload", "holding")
	w.WriteHeader(http.StatusAccepted)
	io.WriteString(w, "first\n")
	w.(http.Flusher).Flush()
	select {
	case <-h.release:
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
	io.WriteString(w, "last\n")
	w.Header().Set("X-Ended", "yes")
}

func TestAnAnswerReachesTheClientAsTheWorkloadWritesIt(t *testing.T) {
	h := newHarnessOf(t, streaming(t), Config{})
	edge := h.edge(t)

	h.intact(t, func() error {
		workload := newHolding()
		h.serve(t, workload)
		res, err := ask(t, edge, http.MethodGet, "/checkout/live", nil)
		if err != nil {
			return err
		}
		require.Equal(t, http.StatusAccepted, res.StatusCode)
		require.Equal(t, "holding", res.Header.Get("X-Workload"))

		read := bufio.NewReader(res.Body)
		first, err := read.ReadString('\n')
		if err != nil {
			return err
		}
		require.Equal(t, "first\n", first)
		select {
		case <-workload.finished:
			t.Fatal("the first line reached the client only once the workload had finished")
		default:
		}

		close(workload.release)
		rest, err := io.ReadAll(read)
		if err != nil {
			return err
		}
		require.Equal(t, "last\n", string(rest))
		require.Equal(t, "yes", res.Trailer.Get("X-Ended"), "and what followed it")
		return nil
	})
}

// digest answers with how many bytes of body it read, and their sha256.
type digest struct{}

func (digest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sum := sha256.New()
	n, err := io.Copy(sum, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	fmt.Fprintf(w, "%d %x", n, sum.Sum(nil))
}

func TestABodyLargerThanAnyBufferArrivesWhole(t *testing.T) {
	// A BODY READ WHOLE WOULD BE REFUSED: the gateway reads at most a kilobyte so.
	m := &meter{}
	h := newHarnessWith(t, streaming(t), Config{MaxBody: 1 << 10}, setup{meter: m})
	h.serve(t, digest{})

	body := make([]byte, 8<<20)
	rand.NewChaCha8([32]byte{}).Read(body)

	// Of no declared length, so it goes in chunks as it is read.
	edge := h.edge(t)
	h.intact(t, func() error {
		res, err := ask(t, edge, http.MethodPost, "/checkout/upload", undeclared{bytes.NewReader(body)})
		if err != nil {
			return err
		}
		got, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}
		require.Equal(t, http.StatusOK, res.StatusCode, string(got))
		require.Equal(t, fmt.Sprintf("%d %x", len(body), sha256.Sum256(body)), string(got))
		return nil
	})

	require.Eventually(t, func() bool { return len(m.recorded()) == 1 }, 5*time.Second, 10*time.Millisecond)
	ev := m.only(t)
	require.Equal(t, OpServe, ev.Op)
	require.Equal(t, int64(len(body)), ev.In, "a streamed body is counted as it passes")
}

// ticking reads its request's body to the end, then sends its events a while apart
// and stops when its request's context ends, as a server-sent stream does.
type ticking struct{ events int }

func (t ticking) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n, err := io.Copy(io.Discard, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: %d bytes\n\n", n)
	for i := range t.events {
		fmt.Fprintf(w, "data: %d\n\n", i)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// A BODY THAT HAS ENDED IS ANSWERED, and in full. Its end reaches the workload as
// HTTP frames it, its last chunk, and the connection is not half-closed after it:
// Go's net/http cancels a handler's context when it reads the end of its connection,
// and this stream would end at its first event.
func TestABodyThatHasEndedIsAnsweredInFull(t *testing.T) {
	h := newHarnessOf(t, streaming(t), Config{})
	h.serve(t, ticking{events: 5})
	edge := h.edge(t)

	h.intact(t, func() error {
		res, err := ask(t, edge, http.MethodPost, "/checkout/events", undeclared{strings.NewReader("a body that ends")})
		if err != nil {
			return err
		}
		got, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}
		require.Equal(t, "data: 16 bytes\n\ndata: 0\n\ndata: 1\n\ndata: 2\n\ndata: 3\n\ndata: 4\n\n", string(got))
		return nil
	})
}

// breaking is a client's body that fails partway through.
type breaking struct{ left int }

func (b *breaking) Read(p []byte) (int, error) {
	if b.left == 0 {
		return 0, errBroken
	}
	n := min(len(p), b.left)
	b.left -= n
	return n, nil
}

func (*breaking) Close() error { return nil }

var errBroken = errors.New("the client went away")

func TestABodyTheClientFailsToFinishIsNotWaitedOn(t *testing.T) {
	h := newHarnessOf(t, streaming(t), Config{})
	h.serve(t, digest{})

	var took time.Duration
	w := again(t, h, func() (*httptest.ResponseRecorder, int) {
		r := httptest.NewRequest(http.MethodPost, "http://shop.example.com/checkout/upload", nil)
		r.Body, r.ContentLength = &breaking{left: 64 << 10}, 1<<20
		w := httptest.NewRecorder()
		started := time.Now()
		h.Gateway.Handler().ServeHTTP(w, r)
		took = time.Since(started)
		return w, w.Code
	})

	require.Equal(t, http.StatusBadGateway, w.Code)
	require.Less(t, took, 10*time.Second,
		"the workload was not left waiting for the rest, nor the client for the timeout")
}

// refusing answers at once, without reading the body it was sent.
type refusing struct{}

func (refusing) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "too large", http.StatusRequestEntityTooLarge)
}

// AN ANSWER THAT COMES BEFORE THE END OF THE BODY ends it: the gateway stops reading
// a body its workload no longer listens to, rather than waiting on the client.
func TestAnAnswerBeforeTheBodyHasEndedStopsReadingIt(t *testing.T) {
	h := newHarnessOf(t, streaming(t), Config{})
	h.serve(t, refusing{})
	edge := h.edge(t)

	h.intact(t, func() error {
		got := unended(t, edge, "/checkout/upload")
		if got.err != nil {
			return got.err
		}
		require.Equal(t, "413 too large\n", got.said)
		return nil
	})
}

// The gateway's own answer before the end of the body ends it too.
func TestARefusalBeforeTheBodyHasEndedStopsReadingIt(t *testing.T) {
	h := newHarnessOf(t, streaming(t), Config{})
	h.serve(t, digest{})
	edge := h.edge(t)

	h.intact(t, func() error {
		got := unended(t, edge, "/nowhere")
		if got.err != nil {
			return got.err
		}
		require.Equal(t, "404 no route matches /nowhere\n", got.said)
		return nil
	})
}

// unended is what edge answers a POST to path whose body stops partway and is not
// ended. It fails the test if the answer waits on the rest of the body.
func unended(t testing.TB, edge *httptest.Server, path string) reply {
	t.Helper()
	body, sending := io.Pipe()
	t.Cleanup(func() { sending.Close() })
	go sending.Write(make([]byte, 1<<10))

	answered := make(chan reply, 1)
	go func() {
		res, err := ask(t, edge, http.MethodPost, path, body)
		if err != nil {
			answered <- reply{err: err}
			return
		}
		got, err := io.ReadAll(res.Body)
		answered <- reply{said: fmt.Sprintf("%d %s", res.StatusCode, got), err: err}
	}()
	select {
	case got := <-answered:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("the gateway waited on a body nobody was reading")
		return reply{}
	}
}

// reply is what a client was answered, read to its end, or why it was not.
type reply struct {
	said string
	err  error
}

func TestAFullWorkerHandsThePortOnBeforeAnyOfTheBodyIsRead(t *testing.T) {
	h := newHarnessWith(t, streaming(t), Config{}, setup{full: true})
	h.serve(t, digest{})
	edge := h.edge(t)

	h.intact(t, func() error {
		res, err := ask(t, edge, http.MethodPost, "/checkout/upload", undeclared{strings.NewReader("an order")})
		if err != nil {
			return err
		}
		got, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}
		require.Equal(t, fmt.Sprintf("8 %x", sha256.Sum256([]byte("an order"))), string(got))
		return nil
	})
	require.Len(t, h.Full.seen(), 1, "the full worker was asked first")
	require.Len(t, h.Workers.seen(), 1, "and the next one was given the body whole")
}

// hinting sends early hints before its answer.
type hinting struct{ hints int }

func (h hinting) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	for range h.hints {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
	}
	io.WriteString(w, "after the hints")
}

func TestInformationalAnswersArePassedOver(t *testing.T) {
	h := newHarnessOf(t, streaming(t), Config{})
	h.serve(t, hinting{hints: 1})
	w := h.do(t, http.MethodGet, "http://shop.example.com/checkout/hinted", "")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "after the hints", w.Body.String())

	// As many as net/http's own client takes, and no more.
	h.serve(t, hinting{hints: maxInformational + 1})
	require.Equal(t, http.StatusBadGateway, h.do(t, http.MethodGet, "http://shop.example.com/checkout/hinted", "").Code)
}

// switching answers by switching protocols.
type switching struct{}

func (switching) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Connection", "Upgrade")
	w.Header().Set("Upgrade", "something-else")
	w.WriteHeader(http.StatusSwitchingProtocols)
}

func TestAWorkloadThatSwitchesProtocolsIsAFailedRoute(t *testing.T) {
	h := newHarnessOf(t, streaming(t), Config{})
	h.serve(t, switching{})
	require.Equal(t, http.StatusBadGateway, h.do(t, http.MethodGet, "http://shop.example.com/checkout/switch", "").Code)
}

// stalling answers nothing until its request ends.
type stalling struct{}

func (stalling) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
}

func TestAPortThatDoesNotAnswerInTimeIsAGatewayTimeout(t *testing.T) {
	h := newHarnessOf(t, streaming(t), Config{Timeout: 300 * time.Millisecond})
	h.serve(t, stalling{})
	require.Equal(t, http.StatusGatewayTimeout, h.do(t, http.MethodGet, "http://shop.example.com/checkout/slow", "").Code)
}

// A STREAM IS STILL BOUNDED BY THE GATEWAY'S TIMEOUT, end to end: past it, the
// answer is cut rather than ended, and the log says why.
func TestAStreamThatOutlivesTheTimeoutIsCut(t *testing.T) {
	log := &said{}
	h := newHarnessWith(t, streaming(t), Config{Timeout: 500 * time.Millisecond}, setup{logger: log})
	edge := h.edge(t)

	h.intact(t, func() error {
		h.serve(t, newHolding())
		res, err := ask(t, edge, http.MethodGet, "/checkout/live", nil)
		if err != nil {
			return err
		}
		read := bufio.NewReader(res.Body)
		first, err := read.ReadString('\n')
		if err != nil {
			return err
		}
		require.Equal(t, "first\n", first)
		_, err = io.ReadAll(read)
		require.Error(t, err, "the answer was cut, not ended")
		return nil
	})
	require.Eventually(t, func() bool {
		return mentions(log.said(), "read error during body copy")
	}, 5*time.Second, 10*time.Millisecond)
}

func mentions(lines []string, part string) bool {
	for _, line := range lines {
		if strings.Contains(line, part) {
			return true
		}
	}
	return false
}

// echoing answers with how it was asked.
type echoing struct{}

func (echoing) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "%s %s %s %s", r.Method, r.Host, r.RequestURI, r.Header.Get("X-Forwarded-For"))
}

func TestTheWorkloadIsAskedAsTheClientAsked(t *testing.T) {
	h := newHarnessOf(t, streaming(t), Config{})
	h.serve(t, echoing{})

	w := h.do(t, http.MethodPost, "http://shop.example.com/checkout/cart?items=2", "an order")
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "POST shop.example.com /checkout/cart?items=2 203.0.113.7", w.Body.String())
}

// failing answers a server error, which is not kept.
type failing struct{}

func (failing) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "not today", http.StatusInternalServerError)
}

func TestAPortsAnswerIsKeptWhenItsGatewayKeepsAnswers(t *testing.T) {
	type testCase struct {
		name     string
		cfg      Config
		workload http.Handler
		asked    int
		again    string
	}
	for _, c := range []testCase{
		{"kept", Config{}, echoing{}, 1, "hit"},
		// An eighth of 64 bytes is less than the answer.
		{"too large to keep", Config{CacheBudget: 64}, echoing{}, 2, "miss"},
		{"not to be kept", Config{}, failing{}, 2, "miss"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarnessOf(t, keepingShop(t), c.cfg)
			h.serve(t, c.workload)

			first := h.do(t, http.MethodGet, "http://shop.example.com/checkout/cart", "")
			require.Equal(t, "miss", first.Header().Get(cacheHeader))
			again := h.do(t, http.MethodGet, "http://shop.example.com/checkout/cart", "")
			require.Equal(t, c.again, again.Header().Get(cacheHeader))
			require.Equal(t, first.Body.String(), again.Body.String())
			require.Len(t, h.Workers.seen(), c.asked)
		})
	}
}

// answering is a workload's port that answers every request with no content.
type answering struct{ Workers }

func (*answering) Conn(context.Context, worker.Callee, string) (net.Conn, error) {
	client, workload := net.Pipe()
	go func() {
		defer workload.Close()
		if _, err := http.ReadRequest(bufio.NewReader(workload)); err == nil {
			io.WriteString(workload, "HTTP/1.1 204 No Content\r\n\r\n")
		}
	}()
	return client, nil
}

func TestAnAnswerIsClosedOnce(t *testing.T) {
	w := httptest.NewRecorder()
	c := &relayed{s: &Service{workers: &answering{}}, w: w, billed: &crossing{w: w}, port: "http"}
	res, err := c.RoundTrip(httptest.NewRequest(http.MethodGet, "http://shop.example.com/", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, res.StatusCode)
	require.NoError(t, res.Body.Close())
	require.NoError(t, res.Body.Close(), "a second close is nothing")
}
