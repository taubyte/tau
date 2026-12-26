package rpc_test

import (
	"testing"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/rpc"
	echov1 "github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1"
)

// A unary call to another node over the client a service holds: what each call
// from one service to another costs, allocations included.
func BenchmarkAUnaryCall(b *testing.B) {
	h := newHarness(b)
	payload := []byte("ping")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := h.client.Unary(b.Context(), connect.NewRequest(&echov1.EchoRequest{Payload: payload})); err != nil {
			b.Fatal(err)
		}
	}
}

// A raw conn a node opens to itself, accepted and closed: what each one costs,
// allocations included.
func BenchmarkAConnToItself(b *testing.B) {
	h := rpc.Self(newHost(b))
	l, err := rpc.ListenConns(h, connsProtocol)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	b.ReportAllocs()
	for b.Loop() {
		c, err := rpc.DialConn(b.Context(), h, h.ID(), connsProtocol)
		if err != nil {
			b.Fatal(err)
		}
		c.Close()
	}
}
