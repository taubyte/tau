package splice_test

import (
	"io"
	"testing"

	"github.com/taubyte/tau/pkg/splice"
)

func BenchmarkBothConnection(b *testing.B) {
	payload := make([]byte, 4096)
	b.ReportAllocs()
	for b.Loop() {
		clientA, serverA := pair(b)
		clientB, serverB := pair(b)
		done := make(chan struct{})
		go func() { splice.Both(serverA, clientB); close(done) }()
		go func() {
			io.Copy(io.Discard, serverB)
			serverB.Close()
		}()
		clientA.Write(payload)
		splice.DoneWriting(clientA)
		io.Copy(io.Discard, clientA)
		<-done
		clientA.Close()
		serverA.Close()
		clientB.Close()
	}
}
