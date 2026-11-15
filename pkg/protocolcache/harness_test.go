package protocolcache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/test"
	"github.com/stretchr/testify/require"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
)

// A small service to cache answers from: keys and values on each node, read over
// HTTP and bound through the node's Server.

var (
	errAbsent = errors.New("no such key")
	errDown   = errors.New("the node could not look")
)

// absences is the service's answers a reader may cache: a key not there.
type absences struct{}

func (absences) Answer(err error) bool { return errors.Is(err, errAbsent) }

// The service's own Watch and Forget, as its proto would declare them.
const (
	watchProcedure  = "/test.v1.KeysService/Watch"
	forgetProcedure = "/test.v1.KeysService/Forget"
)

// service is one node: its keys, its sessions, and the HTTP they are reached over.
type service struct {
	srv  *Server
	http *httptest.Server
	id   libp2ppeer.ID

	mu   sync.Mutex
	keys map[string]string
	down bool
}

func newService(t *testing.T, limits Limits) *service {
	t.Helper()
	s := &service{srv: NewServer(limits, absences{}), id: test.RandPeerIDFatal(t), keys: map[string]string{}}
	t.Cleanup(s.srv.Close)
	mux := http.NewServeMux()
	mux.Handle(watchProcedure, connect.NewServerStreamHandler(watchProcedure,
		func(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
			return s.srv.Watch(ctx, stream)
		}))
	mux.Handle(forgetProcedure, connect.NewUnaryHandler(forgetProcedure,
		func(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
			return connect.NewResponse(s.srv.Forget(req.Msg)), nil
		}))
	mux.HandleFunc("/read", s.read)
	s.http = httptest.NewServer(mux)
	t.Cleanup(s.http.Close)
	return s
}

// set writes key, as the service's database's observer hears it.
func (s *service) set(key, value string) {
	s.mu.Lock()
	s.keys[key] = value
	s.mu.Unlock()
	s.srv.Put(key, []byte(value))
}

func (s *service) lookup(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return "", errDown
	}
	v, ok := s.keys[key]
	if !ok {
		return "", errAbsent
	}
	return v, nil
}

func (s *service) read(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	v, bound, err := Bound(s.srv, r.Header, func() (string, Depends, error) {
		var d Depends
		d.Read(key)
		v, err := s.lookup(key)
		return v, d, err
	})
	if bound {
		w.Header().Set(BoundHeader, "1")
	}
	switch {
	case errors.Is(err, errAbsent):
		w.WriteHeader(http.StatusNotFound)
	case err != nil:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		io.WriteString(w, v)
	}
}

// node is a reader's client of one service node.
type node struct {
	watch  *connect.Client[protocolcachev1.WatchRequest, protocolcachev1.WatchEvent]
	forget *connect.Client[protocolcachev1.ForgetRequest, protocolcachev1.ForgetResponse]
	url    string
	closed chan struct{}
	once   sync.Once
}

func dialNode(s *service) *node {
	return &node{
		watch:  connect.NewClient[protocolcachev1.WatchRequest, protocolcachev1.WatchEvent](s.http.Client(), s.http.URL+watchProcedure),
		forget: connect.NewClient[protocolcachev1.ForgetRequest, protocolcachev1.ForgetResponse](s.http.Client(), s.http.URL+forgetProcedure),
		url:    s.http.URL, closed: make(chan struct{}),
	}
}

func (n *node) Watch(ctx context.Context) (Stream, error) {
	return n.watch.CallServerStream(ctx, connect.NewRequest(&protocolcachev1.WatchRequest{}))
}

func (n *node) Forget(ctx context.Context, session string, entries []uint64) error {
	_, err := n.forget.CallUnary(ctx, connect.NewRequest(&protocolcachev1.ForgetRequest{Session: session, Entries: entries}))
	return err
}

func (n *node) Close() error {
	n.once.Do(func() { close(n.closed) })
	return nil
}

// get reads key, bound as b says.
func (n *node) get(ctx context.Context, key string, b Bind) (string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.url+"/read?key="+url.QueryEscape(key), nil)
	if err != nil {
		return "", false, err
	}
	b.On(req.Header)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", false, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return "", false, err
	}
	bound := res.Header.Get(BoundHeader) == "1"
	switch res.StatusCode {
	case http.StatusOK:
		return string(body), bound, nil
	case http.StatusNotFound:
		return "", bound, errAbsent
	}
	return "", false, errDown
}

// keyRead is a read of one key.
type keyRead struct{ key string }

func (r keyRead) From(ctx context.Context, n *node, b Bind) (string, bool, error) {
	return n.get(ctx, r.key, b)
}

// fleet is the nodes a reader finds, or none.
type fleet struct {
	mu    sync.Mutex
	nodes []*service
}

func (f *fleet) Found() ([]libp2ppeer.ID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.nodes) == 0 {
		return nil, errors.New("no node runs the service")
	}
	var out []libp2ppeer.ID
	for _, s := range f.nodes {
		out = append(out, s.id)
	}
	return out, nil
}

func (f *fleet) Dial(id libp2ppeer.ID) (*node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.nodes {
		if s.id == id {
			return dialNode(s), nil
		}
	}
	return nil, fmt.Errorf("%s is not a node of the service", id)
}

func (f *fleet) drop(s *service) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, held := range f.nodes {
		if held == s {
			f.nodes = append(f.nodes[:i], f.nodes[i+1:]...)
			return
		}
	}
}

// fastLimits beat and flush quickly, so a test waits on neither.
var fastLimits = Limits{Entries: 1 << 10, Beat: 50 * time.Millisecond, Flush: time.Millisecond, Batch: 1024, Queue: 1 << 10}

var fastWatcher = WatcherLimits{Sessions: 2, Retry: 100 * time.Millisecond, Misses: 3, Forget: 10 * time.Millisecond, Open: 5 * time.Second}

// cached is n service nodes, a reader's watcher on them and a cache of their keys.
func cached(t *testing.T, n int, cl CacheLimits) (*fleet, *Watcher[*node], *Cache[*node, keyRead, string]) {
	t.Helper()
	f := &fleet{}
	for range n {
		f.nodes = append(f.nodes, newService(t, fastLimits))
	}
	w := NewWatcher[*node](f, fastWatcher)
	t.Cleanup(w.Close)
	return f, w, NewCache[*node, keyRead, string](w, cl, absences{})
}

// live waits for w to hold n sessions.
func live(t *testing.T, w *Watcher[*node], n int) {
	t.Helper()
	require.Eventually(t, func() bool { return w.Live() == n }, 10*time.Second, 10*time.Millisecond,
		"the reader never held %d sessions", n)
}

var watchedOnly = CacheLimits{Max: 1 << 10, Watched: time.Hour, Unwatched: time.Hour}
