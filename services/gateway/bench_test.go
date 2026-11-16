package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/taubyte/tau/pkg/invoke"
)

// benchGateway is a gateway on a network, so what is measured is a request's whole
// path: the worker it runs on is reached over p2p.
func benchGateway(b *testing.B) http.Handler {
	b.Helper()
	h := newHarness(b, Config{})
	h.Workers.answer(&invoke.Response{Status: http.StatusOK, Body: []byte("ok")})
	return h.Gateway.Handler()
}

func BenchmarkServeHTTP(b *testing.B) {
	gw := benchGateway(b)
	noop := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	type testCase struct {
		name, method, url, body string
		h                       http.Handler
	}
	for _, c := range []testCase{
		{"baseline", http.MethodGet, "http://nobody.example.com/", "", noop},
		{"invoke", http.MethodPost, "http://mcp.example.com/", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, gw},
		{"routed", http.MethodGet, "http://api.example.com/v1/orders", "", gw},
		{"miss", http.MethodGet, "http://nobody.example.com/", "", gw},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				r := httptest.NewRequest(c.method, c.url, strings.NewReader(c.body))
				r.RemoteAddr = "203.0.113.7:51000"
				w := httptest.NewRecorder()
				c.h.ServeHTTP(w, r)
				if w.Code == 0 {
					b.Fatal("no answer")
				}
			}
		})
	}
}

// BenchmarkServeHTTPParallel is a routed request from every core at once: what one
// costs when the host table and the project cache are contended.
func BenchmarkServeHTTPParallel(b *testing.B) {
	gw := benchGateway(b)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r := httptest.NewRequest(http.MethodGet, "http://api.example.com/v1/orders", nil)
			r.RemoteAddr = "203.0.113.7:51000"
			w := httptest.NewRecorder()
			gw.ServeHTTP(w, r)
			if w.Code == 0 {
				b.Fatal("no answer")
			}
		}
	})
}
