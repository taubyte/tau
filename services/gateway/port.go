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
	"net/http/httputil"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/taubyte/tau/pkg/invoke"
	worker "github.com/taubyte/tau/services/worker/client"
)

// A workload declaring `ports: {http: 8080, metrics: 9090}` is invoked on the first.
// A route naming `port: metrics` is proxied instead: the worker hands over a
// connection to that port (Workers.Conn) and HTTP is spoken over it, each way as it
// arrives. Placement still chooses the node.
//
// THE REQUEST ENDS AS HTTP ENDS IT, by its length or its last chunk, and the write
// side is not half-closed after it: Go's net/http cancels a handler's context when it
// reads the end of its connection, which would cut short the streamed answers this
// path exists to carry. Only a body the client failed to finish is cut off, so the
// workload is not left waiting for the rest.
//
// A NODE IS CHOSEN ONCE. The worker client moves to the next candidate only while
// the connection is being opened, before a byte of the body is read. Once it is open
// the body may have started, and a body that has started cannot be sent again, so a
// failure from then on is the answer.

// streams is whether the body goes to the workload as it arrives: the route's
// handler is a port, and no function is handed the request first, as a guard and a
// transformer are each handed the body whole.
func (m match) streams() bool {
	router, _ := m.router()
	guard, _ := m.guard()
	return m.handler().Port != "" && router == "" && guard == "" && m.gateway.Transformer == ""
}

// relayed is one request a route sends to a workload's port.
type relayed struct {
	s      *Service
	w      http.ResponseWriter
	billed *crossing
	at     worker.Callee
	port   string

	// keep says the answer is kept under key for ttl, once all of it has passed.
	keep bool
	key  answerKey
	ttl  time.Duration
}

// serve proxies req to the port and writes what comes back to w as it arrives. A
// streamed body is r's own, read as the client sends it; any other is req's, read
// whole before.
func (c *relayed) serve(ctx context.Context, r *http.Request, req *invoke.Request, streamed bool) {
	in := r.WithContext(ctx)
	u := *r.URL
	u.Path, u.RawPath = req.Path, ""
	if u.Path == "" {
		u.Path = "/"
	}
	in.URL, in.Method, in.Header, in.Trailer = &u, req.Method, req.Headers, nil
	if in.Method == "" {
		in.Method = http.MethodGet
	}

	if streamed {
		// The body is read while the answer is written, which HTTP/1 forbids a
		// handler unless it asks.
		http.NewResponseController(c.w).EnableFullDuplex()
		in.Body = &upload{body: r.Body, read: &c.billed.in}
	} else {
		in.Body, in.ContentLength = io.NopCloser(bytes.NewReader(req.Body)), int64(len(req.Body))
	}

	proxy := httputil.ReverseProxy{
		Rewrite:        c.rewrite,
		Transport:      c,
		FlushInterval:  -1,
		BufferPool:     copying{},
		ErrorLog:       c.s.relayLog,
		ModifyResponse: c.answered,
		ErrorHandler:   c.failed,
	}
	proxy.ServeHTTP(c.w, in)
}

// rewrite says who asked, and that the connection carries this one request.
func (c *relayed) rewrite(pr *httputil.ProxyRequest) {
	pr.SetXForwarded()
	pr.Out.Close = true
}

// answered is a workload's answer on its way out: a served request, kept as it
// passes when the gateway keeps it.
func (c *relayed) answered(res *http.Response) error {
	c.billed.served = true
	if !c.keep {
		return nil
	}
	c.w.Header().Set(cacheHeader, "miss")
	if ttl := keepable(res.StatusCode, res.Header, c.ttl); ttl > 0 {
		now := c.s.now()
		res.Body = &keeping{ReadCloser: res.Body, answers: c.s.answers, k: &kept{
			key: c.key, status: res.StatusCode, headers: res.Header, stored: now, expires: now.Add(ttl),
		}}
	}
	return nil
}

// failed is a port that gave no answer.
func (c *relayed) failed(w http.ResponseWriter, _ *http.Request, err error) {
	c.s.logger.Warnf("%s/%s %s/%s could not be served: %v", c.at.Project, c.at.Environment, c.at.Kind, c.at.Name, err)
	refuse(w, statusFor(err), whyNot(err, "this route could not be served"))
}

var (
	// errUpgrade is a workload switching protocols, which a port route does not carry.
	errUpgrade = errors.New("the workload switched protocols")
	errMethod  = errors.New("not a method HTTP can carry")
)

// RoundTrip speaks one request over a connection to the port: written as the body
// arrives while the answer is read, so neither waits for the other.
func (c *relayed) RoundTrip(out *http.Request) (*http.Response, error) {
	// A method is a token, as a header's name is: a transformer's rewrite that is
	// not one would put a request line on the wire that HTTP cannot parse.
	if !httpguts.ValidHeaderFieldName(out.Method) {
		return nil, c.wrap(fmt.Errorf("%w: %q", errMethod, out.Method))
	}

	ctx := out.Context()
	opened, err := c.s.workers.Conn(ctx, c.at, c.port)
	if err != nil {
		return nil, c.wrap(err)
	}
	conn := &noting{Conn: opened}

	a := &answer{conn: conn, w: c.w, sent: make(chan struct{})}
	a.body, _ = out.Body.(*upload)
	a.stop = context.AfterFunc(ctx, a.expire)
	go a.send(out)

	res, err := a.read(out)
	if err == nil && res.StatusCode == http.StatusSwitchingProtocols {
		err = errUpgrade
	}
	if err != nil {
		// Closing ends the client's body where it is, which net/http takes for the
		// client gone: what ended the request is read before.
		ended := ctx.Err()
		a.Close()
		switch {
		case ended != nil:
			err = ended
		case conn.err != nil && !errors.Is(err, conn.err):
			err = fmt.Errorf("%w: %w", conn.err, err)
		}
		return nil, c.wrap(err)
	}
	a.ReadCloser = res.Body
	res.Body = a
	return res, nil
}

// noting is a port's connection noting the first error a read on it met: an answer
// cut partway through its head reads to net/http as a malformed one, and what cut
// it is the reason. Only the goroutine reading the answer reads from it.
type noting struct {
	net.Conn
	err error
}

func (n *noting) Read(p []byte) (int, error) {
	got, err := n.Conn.Read(p)
	if err != nil && n.err == nil {
		n.err = err
	}
	return got, err
}

func (c *relayed) wrap(err error) error {
	return fmt.Errorf("gateway: %s/%s on port %q: %w", c.at.Kind, c.at.Name, c.port, err)
}

// answer is a workload's answer read off its connection while the request is still
// written to it. Closing it ends both.
type answer struct {
	io.ReadCloser
	conn   net.Conn
	w      http.ResponseWriter
	reader *bufio.Reader
	body   *upload
	stop   func() bool
	sent   chan struct{}
	closed bool
}

// send writes the request, its body as it is read.
func (a *answer) send(out *http.Request) {
	defer close(a.sent)
	bw := requestWriters.Get().(*bufio.Writer)
	bw.Reset(a.conn)
	err := out.Write(bw)
	if err == nil {
		err = bw.Flush()
	}
	bw.Reset(nil)
	requestWriters.Put(bw)

	if err != nil && a.body != nil && a.body.failed {
		a.conn.Close()
	}
}

// read is the first answer that is not informational. Informational answers are
// passed over, as many as net/http's own client takes before it gives up.
func (a *answer) read(out *http.Request) (*http.Response, error) {
	a.reader = answerReaders.Get().(*bufio.Reader)
	a.reader.Reset(a.conn)
	for range maxInformational + 1 {
		res, err := http.ReadResponse(a.reader, out)
		if err != nil || res.StatusCode < 100 || res.StatusCode > 199 || res.StatusCode == http.StatusSwitchingProtocols {
			return res, err
		}
	}
	return nil, errInformational
}

const maxInformational = 5

var errInformational = errors.New("the workload answered only informational responses")

// expire ends the connection's reads and writes where they are. It closes rather
// than sets a deadline, which not every stream keeps.
func (a *answer) expire() { a.conn.Close() }

// longAgo is a deadline already past.
var longAgo = time.Unix(1, 0)

// Close ends the answer and the request: the connection first, so nothing drains
// an answer nobody reads, then a body the client is still sending, which the
// workload no longer listens to.
func (a *answer) Close() error {
	if a.closed {
		return nil
	}
	a.closed = true
	a.stop()
	a.conn.Close()
	if a.ReadCloser != nil {
		a.ReadCloser.Close()
	}
	if a.body != nil && !a.body.ended.Load() {
		http.NewResponseController(a.w).SetReadDeadline(longAgo)
	}
	<-a.sent
	a.reader.Reset(nil)
	answerReaders.Put(a.reader)
	return nil
}

// upload is a client's body on its way to a workload, counted as it goes.
type upload struct {
	body io.ReadCloser
	read *int64
	// ended is the body read to its end; failed is the client failing to send it.
	ended  atomic.Bool
	failed bool
}

func (u *upload) Read(p []byte) (int, error) {
	n, err := u.body.Read(p)
	*u.read += int64(n)
	switch {
	case err == io.EOF:
		u.ended.Store(true)
	case err != nil:
		u.failed = true
	}
	return n, err
}

func (u *upload) Close() error { return u.body.Close() }

// keeping is an answer on its way to the client, kept once all of it has passed.
// One larger than a kept answer may be is passed on and not kept.
type keeping struct {
	io.ReadCloser
	answers *answers
	k       *kept
	done    bool
}

func (k *keeping) Read(p []byte) (int, error) {
	n, err := k.ReadCloser.Read(p)
	if k.done {
		return n, err
	}
	k.k.body = append(k.k.body, p[:n]...)
	switch {
	case int64(len(k.k.body)) > k.answers.budget/8:
		k.done, k.k.body = true, nil
	case err == io.EOF:
		k.done = true
		k.answers.put(k.k)
	}
	return n, err
}

// The buffers a request is written and its answer read and copied through, reused
// across requests.
var (
	requestWriters = sync.Pool{New: func() any { return bufio.NewWriterSize(nil, bufferSize) }}
	answerReaders  = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, bufferSize) }}
	copyBuffers    = sync.Pool{New: func() any { return new([copySize]byte) }}
)

const (
	bufferSize = 4 << 10
	copySize   = 32 << 10
)

// copying is copyBuffers as the pool a ReverseProxy copies an answer through.
type copying struct{}

func (copying) Get() []byte  { return copyBuffers.Get().(*[copySize]byte)[:] }
func (copying) Put(b []byte) { copyBuffers.Put((*[copySize]byte)(b)) }

// warnings is a Service's log as the writer a log.Logger needs.
type warnings struct{ s *Service }

func (w warnings) Write(p []byte) (int, error) {
	w.s.logger.Warnf("%s", bytes.TrimSuffix(p, []byte("\n")))
	return len(p), nil
}
